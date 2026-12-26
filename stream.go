package http2

import (
	"sync"
	"sync/atomic"
	"time"

	"github.com/valyala/fasthttp"
)

type StreamState int8

const (
	StreamStateIdle StreamState = iota
	StreamStateReserved
	StreamStateOpen
	StreamStateHalfClosed
	StreamStateClosed
)

func (ss StreamState) String() string {
	switch ss {
	case StreamStateIdle:
		return "Idle"
	case StreamStateReserved:
		return "Reserved"
	case StreamStateOpen:
		return "Open"
	case StreamStateHalfClosed:
		return "HalfClosed"
	case StreamStateClosed:
		return "Closed"
	}

	return "IDK"
}

type Stream struct {
	startedAt           time.Time
	ctx                 *fasthttp.RequestCtx
	pendingData         []byte
	scheme              []byte
	previousHeaderBytes []byte

	window     int64
	sendWindow int64

	// keeps track of the number of frames received for the current header block
	headerBlockNum int

	contentLength     int64
	bodyBytesReceived int64
	pendingMu         sync.Mutex
	id                uint32
	recvWindowSize    int32

	// headerListSize accumulates the decoded header list size (name + value + 32
	// per field, per RFC 7541 §4.1) across the current header block.
	// It is reset at the start of every new complete header block.
	headerListSize uint32

	// flushed is closed when no data is pending anymore, see whenFlushed.
	flushed chan struct{}

	// canceled is set when the stream is closed before its response is complete.
	canceled atomic.Bool

	pendingDataEndStream bool
	responseStarted      bool

	// handling is true until the handler returned and its response is sent, or
	// waits to be sent. The ctx belongs to the handler as long. Only handleStreams
	// uses it.
	handling bool

	responseEnded bool
	state         StreamState

	// isTrailer is true once we have already finished the initial request
	// headers and are now processing a trailing HEADERS frame.
	isTrailer bool

	// original type
	origType         FrameType
	headersFinished  bool
	pendingEndStream bool

	// headerErr is the first error in the headers that only concerns the stream.
	// The rest of them still has to be decoded, because all streams share the
	// header table, so the error is only returned at the end.
	headerErr error

	// Header validation tracking
	regularHeaderSeen bool
	seenMethod        bool
	seenScheme        bool
	seenPath          bool
	seenAuthority     bool
	isConnect         bool
}

var streamPool = sync.Pool{
	New: func() any {
		return &Stream{}
	},
}

func NewStream(id uint32, recvWin, sendWin int32) *Stream {
	strm := streamPool.Get().(*Stream)
	strm.id = id
	strm.window = int64(recvWin)
	strm.recvWindowSize = recvWin
	strm.sendWindow = int64(sendWin)
	strm.pendingData = strm.pendingData[:0]
	strm.pendingDataEndStream = false
	strm.flushed = nil
	strm.canceled.Store(false)
	strm.responseStarted = false
	strm.handling = false
	strm.responseEnded = false
	strm.state = StreamStateIdle
	strm.headersFinished = false
	strm.pendingEndStream = false
	strm.startedAt = time.Time{}
	strm.previousHeaderBytes = strm.previousHeaderBytes[:0]
	strm.ctx = nil
	strm.scheme = append(strm.scheme[:0], "https"...)
	strm.origType = 0
	strm.headerBlockNum = 0
	strm.headerListSize = 0
	strm.isTrailer = false
	strm.headerErr = nil
	strm.regularHeaderSeen = false
	strm.seenMethod = false
	strm.seenScheme = false
	strm.seenPath = false
	strm.seenAuthority = false
	strm.isConnect = false
	strm.contentLength = -1
	strm.bodyBytesReceived = 0

	return strm
}

func (s *Stream) ID() uint32 {
	return s.id
}

func (s *Stream) SetID(id uint32) {
	s.id = id
}

func (s *Stream) State() StreamState {
	return s.state
}

func (s *Stream) SetState(state StreamState) {
	s.state = state
}

func (s *Stream) Window() int32 {
	return int32(s.window)
}

func (s *Stream) SetWindow(win int32) {
	s.window = int64(win)
	s.recvWindowSize = win
}

func (s *Stream) IncrWindow(win int32) {
	s.window += int64(win)
}

func (s *Stream) SendWindow() int32 {
	return int32(s.sendWindow)
}

func (s *Stream) SetSendWindow(win int32) {
	s.sendWindow = int64(win)
}

func (s *Stream) IncrSendWindow(win int32) {
	s.sendWindow += int64(win)
}

func (s *Stream) Ctx() *fasthttp.RequestCtx {
	return s.ctx
}

func (s *Stream) SetData(ctx *fasthttp.RequestCtx) {
	s.ctx = ctx
}

// String returns a human-readable representation of the stream.
func (s *Stream) String() string {
	return "Stream{id=" + uitoa(uint64(s.id)) + ", state=" + s.state.String() +
		", window=" + itoa(s.window) + ", sendWindow=" + itoa(s.sendWindow) + "}"
}

func uitoa(n uint64) string {
	if n < 10 {
		return string(rune('0' + n))
	}
	var buf [20]byte
	i := len(buf) - 1
	for n > 0 {
		buf[i] = byte('0' + n%10)
		n /= 10
		i--
	}
	return string(buf[i+1:])
}

func itoa(n int64) string {
	if n < 0 {
		return "-" + uitoa(uint64(-n))
	}
	return uitoa(uint64(n))
}

// hasPendingData returns whether data, or the end of the stream, is waiting for
// flow-control credit.
func (s *Stream) hasPendingData() bool {
	s.pendingMu.Lock()
	defer s.pendingMu.Unlock()

	return len(s.pendingData) > 0 || s.pendingDataEndStream
}

// takePendingData removes the first n bytes from the pending data and returns
// them. endStream is true if they are the end of the response.
func (s *Stream) takePendingData(n int) (data []byte, endStream bool) {
	s.pendingMu.Lock()
	defer s.pendingMu.Unlock()

	data, s.pendingData = s.pendingData[:n], s.pendingData[n:]
	if len(s.pendingData) > 0 {
		return data, false
	}

	endStream = s.pendingDataEndStream
	s.pendingData = nil
	s.pendingDataEndStream = false
	if endStream {
		s.responseEnded = true
	}
	s.wakeWaiting()

	return data, endStream
}

// dropResponse drops the rest of the response. It returns false if the response is
// complete already.
func (s *Stream) dropResponse() bool {
	s.pendingMu.Lock()
	defer s.pendingMu.Unlock()

	if s.responseEnded {
		return false
	}

	s.pendingData = nil
	s.pendingDataEndStream = false
	s.responseEnded = true
	s.wakeWaiting()

	return true
}

// whenFlushed returns a channel that is closed when no data is pending anymore, or
// nil if that is the case already.
func (s *Stream) whenFlushed() <-chan struct{} {
	s.pendingMu.Lock()
	defer s.pendingMu.Unlock()

	if len(s.pendingData) == 0 && !s.pendingDataEndStream {
		return nil
	}
	if s.flushed == nil {
		s.flushed = make(chan struct{})
	}

	return s.flushed
}

// wakeWaiting closes the channel of whenFlushed. The caller must hold pendingMu.
func (s *Stream) wakeWaiting() {
	if s.flushed != nil {
		close(s.flushed)
		s.flushed = nil
	}
}
