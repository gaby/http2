package http2

import (
	"bytes"
	"io"
	"net/http"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"
	"github.com/valyala/fasthttp/fasthttputil"
	xhttp2 "golang.org/x/net/http2"
)

// The server echoes while it reads and its window is smaller than the body, so
// both sides depend on window updates from the other during the upload.
func TestConnDoUploadsBodyLargerThanWindow(t *testing.T) {
	pipes := fasthttputil.NewPipeConns()
	server := &xhttp2.Server{
		MaxUploadBufferPerConnection: 1<<16 - 1,
		MaxUploadBufferPerStream:     1<<16 - 1,
	}
	go server.ServeConn(pipes.Conn2(), &xhttp2.ServeConnOpts{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.Copy(w, r.Body)
		}),
	})

	c := NewConn(pipes.Conn1(), ConnOpts{})
	require.NoError(t, c.Handshake())
	defer c.Close()

	body := bytes.Repeat([]byte("0123456789abcdef"), 4<<20/16)
	req, res := uploadRequest(0), &fasthttp.Response{}
	req.SetRequestURI("http://localhost/")
	req.SetBody(body)

	require.NoError(t, c.Do(req, res))
	require.True(t, bytes.Equal(body, res.Body()), "got %d bytes, want %d", len(res.Body()), len(body))
}

func TestConnDoWaitsForWindow(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, server := newConnWithPeer(t)
		done := startStalledUpload(c, server)

		// The server is slow to read the body, or far away.
		time.Sleep(5 * time.Second)
		server.write(0, windowUpdate(1<<20))
		server.write(1, windowUpdate(1<<20))

		fr := server.next(1)
		require.Equal(t, FrameData, fr.Type())
		require.True(t, fr.Flags().Has(FlagEndStream))
		server.respond(1)
		require.NoError(t, waitDo(t, done))
		requireConnUsable(t, c, server)
	})
}

func TestConnAnswersPingWhileWaitingForWindow(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, server := newConnWithPeer(t)
		startStalledUpload(c, server)

		server.write(0, AcquireFrame(FramePing))

		fr := server.next(0)
		require.Equal(t, FramePing, fr.Type())
		require.True(t, fr.Body().(*Ping).IsAck())
	})
}

func TestConnDoStopsUploadOnStreamReset(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, server := newConnWithPeer(t)
		done := startStalledUpload(c, server)

		server.reset(1, StreamCanceled)

		requireStreamReset(t, waitDo(t, done), StreamCanceled)
		requireUploadStopped(t, c, server)
		requireConnUsable(t, c, server)
	})
}

// A server may answer without reading the whole body. The client has to reset the
// stream then, because the server keeps it open for the rest of the body.
func TestConnDoStopsUploadOnEarlyResponse(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, server := newConnWithPeer(t)
		done := startStalledUpload(c, server)

		server.respond(1)

		require.NoError(t, waitDo(t, done))
		fr := server.next(1)
		require.Equal(t, FrameResetStream, fr.Type())
		require.Equal(t, StreamCanceled, fr.Body().(*RstStream).Code())
		requireUploadStopped(t, c, server)
		requireConnUsable(t, c, server)
	})
}

func TestClientRoundTripTimeoutStopsUpload(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, server := newConnWithPeer(t)
		client := createClient(&Dialer{}, ClientOpts{MaxResponseTime: time.Second})
		client.conns.PushBack(c)

		req := uploadRequest(stalledUploadSize)
		done := make(chan error, 1)
		go func() {
			_, err := client.RoundTrip(nil, req, &fasthttp.Response{})
			req.SetBody(bytes.Repeat([]byte("x"), stalledUploadSize)) // the caller reuses it
			done <- err
		}()
		server.readStalledUpload()

		require.ErrorIs(t, waitDo(t, done), ErrRequestCanceled)
		require.Equal(t, FrameResetStream, server.next(1).Type())
		requireUploadStopped(t, c, server)
		requireConnUsable(t, c, server)
	})
}

// A request can time out while it is queued behind an upload. The caller may
// have reused it by the time the connection gets to it.
func TestConnSkipsRequestResolvedWhileQueued(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, server := newConnWithPeer(t)
		done := startStalledUpload(c, server)

		queued := &Ctx{Request: &fasthttp.Request{}, Response: &fasthttp.Response{}, Err: make(chan error, 1)}
		c.Write(queued)
		queued.resolve(ErrRequestCanceled)

		server.reset(1, StreamCanceled)
		require.Error(t, waitDo(t, done))
		requireConnUsable(t, c, server) // stream 3 is the next request, not the queued one
	})
}

// stalledUploadSize is one byte more than what fits in the default window.
const stalledUploadSize = 1 << 16

// startStalledUpload sends a request and returns once the client can't send more
// of its body without window credit.
func startStalledUpload(c *Conn, server *framePeer) <-chan error {
	done := goDo(c, uploadRequest(stalledUploadSize))
	server.readStalledUpload()

	return done
}

func (p *framePeer) readStalledUpload() {
	p.t.Helper()

	require.Equal(p.t, FrameHeaders, p.next(1).Type())
	for received := 0; received < stalledUploadSize-1; {
		fr := p.next(1)
		require.Equal(p.t, FrameData, fr.Type())
		received += fr.Len()
	}
	synctest.Wait()
}

func windowUpdate(n int) *WindowUpdate {
	wu := AcquireFrame(FrameWindowUpdate).(*WindowUpdate)
	wu.SetIncrement(n)

	return wu
}

func uploadRequest(size int) *fasthttp.Request {
	req := &fasthttp.Request{}
	req.Header.SetMethod(fasthttp.MethodPost)
	req.SetBody(make([]byte, size))

	return req
}

// requireUploadStopped checks that window credit doesn't resume the upload on
// stream 1, by looking for a PING reply as the next frame.
func requireUploadStopped(t *testing.T, c *Conn, server *framePeer) {
	t.Helper()

	server.write(0, windowUpdate(1<<20))
	server.write(1, windowUpdate(1<<20))
	time.Sleep(time.Minute)
	require.False(t, c.Closed())

	server.write(0, AcquireFrame(FramePing))
	require.Equal(t, FramePing, server.next(0).Type())
}
