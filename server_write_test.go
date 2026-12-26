package http2

import (
	"bufio"
	"bytes"
	"errors"
	"io"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"
	"github.com/valyala/fasthttp/fasthttputil"
)

// The client doesn't know that a stream is finished until it gets the last
// frame, so it may still send window updates for the data before that.
func TestServerIgnoresWindowUpdateOnFinishedStream(t *testing.T) {
	client := newServerWithPeer(t, ServerConfig{}, 1<<30, []byte("hello"))

	for _, stream := range []uint32{1, 3} {
		client.get(stream)
		require.Equal(t, FrameHeaders, client.next(stream).Type())
		require.True(t, client.next(stream).Flags().Has(FlagEndStream))
		client.write(stream, windowUpdate(5))
	}

	client.write(0, AcquireFrame(FramePing))
	require.Equal(t, FramePing, client.next(0).Type())
}

func TestServerSendsResponseLargerThanWriteQueue(t *testing.T) {
	body := testBody(5 << 20)
	client := newServerWithPeer(t, ServerConfig{}, 1<<30, body)

	client.get(1)
	time.Sleep(100 * time.Millisecond) // the client is slower than the server

	got, err := client.readBody(1)
	require.NoError(t, err)
	require.True(t, bytes.Equal(body, got), "got %d bytes, want %d", len(got), len(body))
}

// Shutdown handles one connection after the other, so a client that doesn't read
// must not hold it up for as long as a response may wait.
func TestServerShutdownIsNotHeldUpByStuckClient(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, client := newServerAndPeer(t, ServerConfig{}, 1<<30, testBody(5<<20))
		client.get(1)
		synctest.Wait()

		start := time.Now()
		s.Shutdown()
		require.LessOrEqual(t, time.Since(start), 2*time.Second)
	})
}

// The end of a response can depend on credit for the connection, which does not
// come with a frame on its stream. The stream has to be closed all the same.
func TestServerClosesStreamFinishedByConnectionWindow(t *testing.T) {
	body := testBody(int(defaultWindowSize) + 1)
	client := newServerWithPeer(t, ServerConfig{MaxConcurrentStreams: 1}, 0, body)

	for stream := uint32(1); stream < 40; stream += 2 {
		client.get(stream)
		require.Equal(t, FrameHeaders, client.next(stream).Type(), "stream %d", stream)

		var got []byte
		for end := false; !end; {
			fr := client.next(stream)
			require.Equal(t, FrameData, fr.Type())
			got = append(got, fr.Body().(*Data).Data()...)
			end = fr.Flags().Has(FlagEndStream)
			client.write(0, windowUpdate(fr.Len()))
		}
		require.True(t, bytes.Equal(body, got))
	}
}

// A response must never look complete when a part of it is missing.
func TestServerClosesConnectionWhenClientStopsReading(t *testing.T) {
	body := testBody(5 << 20)
	client := newServerWithPeer(t, ServerConfig{EnqueueTimeout: 50 * time.Millisecond}, 1<<30, body)

	client.get(1)
	time.Sleep(300 * time.Millisecond)

	got, err := client.readBody(1)
	require.Error(t, err)
	require.True(t, bytes.HasPrefix(body, got), "got data that is not the start of the response")
}

// Data that was queued before the client reduced the window still goes out, in
// order: it is ahead of the acknowledgement of the new settings.
func TestServerWriteLoopKeepsOrderWhenWindowShrinks(t *testing.T) {
	out := &bytes.Buffer{}
	sc, strm := newServerConnWithStream(out, 100)

	sc.queueData(strm, []byte("one"), false)
	sc.queueData(strm, []byte("two"), true)
	settings := &Settings{}
	settings.SetMaxWindowSize(0)
	sc.handleSettings(settings)

	close(sc.writer)
	sc.writeLoop()
	require.Equal(t, []string{"one", "two END", "FrameSettings"}, frameLog(t, out))
}

func TestServerQueueDataKeepsOrderBehindPendingData(t *testing.T) {
	for name, tail := range map[string]string{"data": "two", "only the end of the stream": ""} {
		t.Run(name, func(t *testing.T) {
			out := &bytes.Buffer{}
			sc, strm := newServerConnWithStream(out, 0)

			sc.queueData(strm, []byte("one"), false)
			strm.sendWindow = 100 // the client grants credit, but it is not used yet
			sc.queueData(strm, []byte(tail), true)
			sc.flushPendingData(strm)

			close(sc.writer)
			sc.writeLoop()
			log := frameLog(t, out)
			require.Equal(t, "onetwo END"[:3+len(tail)]+" END", joinData(log))
			require.True(t, sc.responseComplete(strm))
		})
	}
}

// newServerWithPeer serves body on a connection and returns the client end. The
// client grants credit for the connection on top of the default, and more than
// enough for every stream.
func newServerWithPeer(t *testing.T, cnf ServerConfig, credit int, body []byte) *framePeer {
	t.Helper()

	_, client := newServerAndPeer(t, cnf, credit, body)

	return client
}

func newServerAndPeer(t *testing.T, cnf ServerConfig, credit int, body []byte) (*Server, *framePeer) {
	t.Helper()

	return newHandlerAndPeer(t, cnf, credit, func(ctx *fasthttp.RequestCtx) { ctx.SetBody(body) })
}

func newHandlerAndPeer(t *testing.T, cnf ServerConfig, credit int, h fasthttp.RequestHandler) (*Server, *framePeer) {
	t.Helper()

	s := &Server{s: &fasthttp.Server{Handler: h}, cnf: cnf}

	return s, servePeer(t, s, credit)
}

func servePeer(t *testing.T, s *Server, credit int) *framePeer {
	t.Helper()

	s.cnf.defaults()

	pipes := fasthttputil.NewPipeConns()
	served := make(chan struct{})
	go func() {
		defer close(served)
		_ = s.ServeConn(pipes.Conn2())
	}()

	client := newFramePeer(t, pipes.Conn1())
	t.Cleanup(func() {
		_ = client.c.Close()
		<-served
		time.Sleep(goawayFlushDelay) // of writeLoop
	})
	require.NoError(t, client.c.SetReadDeadline(time.Now().Add(10*time.Second)))

	settings := AcquireFrame(FrameSettings).(*Settings)
	settings.SetMaxWindowSize(1 << 30)
	require.NoError(t, WritePreface(client.bw))
	client.write(0, settings)
	if credit > 0 {
		client.write(0, windowUpdate(credit))
	}

	return client
}

func (p *framePeer) get(stream uint32) {
	p.t.Helper()

	p.write(stream, makeHeaders(stream, AcquireHPACK(), true, true, map[string]string{
		string(StringAuthority): "localhost",
		string(StringMethod):    fasthttp.MethodGet,
		string(StringPath):      "/",
		string(StringScheme):    "https",
	}).Body())
}

// readBody returns the data of a response. The error is nil if the server ended
// the stream.
func (p *framePeer) readBody(stream uint32) (body []byte, err error) {
	for {
		fr, err := ReadFrameFrom(p.br)
		if err != nil {
			return body, err
		}

		if fr.Stream() != stream {
			continue
		}
		if data, ok := fr.Body().(*Data); ok {
			body = append(body, data.Data()...)
		}
		if fr.Flags().Has(FlagEndStream) {
			return body, nil
		}
	}
}

func newServerConnWithStream(out io.Writer, window int32) (*serverConn, *Stream) {
	sc := &serverConn{
		bw:           bufio.NewWriter(out),
		writer:       make(chan *FrameHeader, 16),
		clientWindow: 100,
		pingInterval: -1,
	}
	sc.initialClientWindow.Store(int64(window))
	strm := NewStream(1, 100, window)
	sc.addActiveStream(strm)

	return sc, strm
}

func frameLog(t *testing.T, out *bytes.Buffer) (log []string) {
	t.Helper()

	for r := bufio.NewReader(out); ; {
		fr, err := ReadFrameFrom(r)
		if errors.Is(err, io.EOF) {
			return log
		}
		require.NoError(t, err)

		entry := fr.Type().String()
		if data, ok := fr.Body().(*Data); ok {
			entry = string(data.Data())
			if data.EndStream() {
				entry += " END"
			}
		}
		log = append(log, entry)
	}
}

func joinData(log []string) string {
	var b bytes.Buffer
	for _, entry := range log {
		b.WriteString(entry)
	}

	return b.String()
}

// testBody returns data in which every part is different.
func testBody(size int) []byte {
	body := make([]byte, size)
	for i := range body {
		body[i] = byte(i / 1000)
	}

	return body
}
