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

func TestClientRoundTripTimeoutFreesStream(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, server := newConnWithPeer(t)

		require.ErrorIs(t, roundTrip(c, time.Second, &fasthttp.Request{}, &fasthttp.Response{}), ErrRequestCanceled)

		require.Equal(t, FrameHeaders, server.next(1).Type())
		require.Equal(t, FrameResetStream, server.next(1).Type())
		requireConnUsable(t, c, server)
	})
}

// The server only frees the stream when it gets the reset, so opening another
// one before that could exceed its limit.
func TestConnCancelHoldsStreamUntilResetIsSent(t *testing.T) {
	c := NewConn(&stubConn{}, ConnOpts{})
	c.serverS.SetMaxConcurrentStreams(1)
	ctx := &Ctx{Request: &fasthttp.Request{}, Response: &fasthttp.Response{}, Err: make(chan error, 1)}
	require.NoError(t, c.writeRequest(ctx))

	require.NoError(t, c.Cancel(ctx))
	require.False(t, c.CanOpenStream())

	require.NoError(t, c.writeControlFrame(<-c.out))
	require.True(t, c.CanOpenStream())
}

func TestConnCancelEndsRequest(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, server := newConnWithPeer(t)

		ctx := &Ctx{Request: &fasthttp.Request{}, Response: &fasthttp.Response{}, Err: make(chan error, 1)}
		c.Write(ctx)
		require.Equal(t, FrameHeaders, server.next(1).Type())

		require.NoError(t, c.Cancel(ctx))

		require.ErrorIs(t, waitDo(t, ctx.Err), ErrRequestCanceled)
		require.Equal(t, FrameResetStream, server.next(1).Type())
		requireConnUsable(t, c, server)
	})
}

// A reset on stream 0 is a connection error for the server.
func TestClientRoundTripTimeoutBeforeSendingIsNotReset(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, server := newConnWithPeer(t)
		startStalledUpload(c, server)

		require.ErrorIs(t, roundTrip(c, time.Second, &fasthttp.Request{}, &fasthttp.Response{}), ErrRequestCanceled)

		server.write(0, AcquireFrame(FramePing))
		require.Equal(t, FramePing, server.next(0).Type())
	})
}

func TestClientRoundTripTimeoutDoesNotWaitForBodyStream(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, server := newConnWithPeer(t)

		stream, feed := io.Pipe()
		req := uploadRequest(0)
		req.SetBodyStream(stream, -1)
		start := time.Now()
		require.ErrorIs(t, roundTrip(c, time.Second, req, &fasthttp.Response{}), ErrRequestCanceled)
		require.Equal(t, time.Second, time.Since(start))

		// The request is not sent once its body is complete.
		require.NoError(t, feed.Close())
		done := goDo(c, &fasthttp.Request{})
		require.Equal(t, FrameHeaders, server.next(1).Type())
		server.respond(1)
		require.NoError(t, waitDo(t, done))
	})
}

// A panic in the caller's body stream fails the connection, not the process.
func TestConnSurvivesPanicInBodyStream(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, _ := newConnWithPeer(t)

		req := uploadRequest(0)
		req.SetBodyStream(panicReader{}, -1)
		require.ErrorIs(t, roundTrip(c, time.Second, req, &fasthttp.Response{}), ErrRequestCanceled)
		require.True(t, c.Closed())
	})
}

type panicReader struct{}

func (panicReader) Read([]byte) (int, error) { panic("body stream") }

func TestClientRoundTripTimeoutIgnoresLateFrames(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, server := newConnWithPeer(t)

		res := &fasthttp.Response{}
		require.ErrorIs(t, roundTrip(c, time.Second, &fasthttp.Request{}, res), ErrRequestCanceled)
		res.SetBodyString("reused by the caller")
		require.Equal(t, FrameHeaders, server.next(1).Type())
		require.Equal(t, FrameResetStream, server.next(1).Type())

		// The server sent a response before it got the reset, with enough data to
		// use up over half of the connection window.
		server.write(1, headerBlock(false, 0x88, 0x40, 3, 'x', '-', 'a', 1, '1')) // :status: 200, x-a: 1
		for range 40 {
			data := AcquireFrame(FrameData).(*Data)
			data.SetData(make([]byte, defaultDataFrameSize))
			server.write(1, data)
		}
		synctest.Wait()

		require.Equal(t, "reused by the caller", string(res.Body()))
		require.Empty(t, res.Header.Peek("X-A"))

		// The window is shared, so the client has to renew it.
		fr, err := ReadFrameFrom(server.br)
		require.NoError(t, err)
		require.Equal(t, FrameWindowUpdate, fr.Type())
		require.Zero(t, fr.Stream())

		// The header table is shared too: x-a is now its first dynamic entry.
		req := &fasthttp.Request{}
		req.SetRequestURI("https://localhost/")
		done := make(chan error, 1)
		go func() { done <- c.Do(req, res) }()
		require.Equal(t, FrameHeaders, server.next(3).Type())
		server.write(3, headerBlock(true, 0x88, 0x80|62)) // :status: 200, x-a: 1
		require.NoError(t, waitDo(t, done))
		require.Equal(t, "1", string(res.Header.Peek("X-A")))
	})
}

// The caller may reuse the request and the response as soon as RoundTrip
// returns. Run with the race detector, this fails if the connection still uses
// them, whatever it was doing when the timeout hit.
func TestClientRoundTripTimeoutReleasesRequestAndResponse(t *testing.T) {
	pipes := fasthttputil.NewPipeConns()
	go new(xhttp2.Server).ServeConn(pipes.Conn2(), &xhttp2.ServeConnOpts{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.Copy(w, r.Body)
		}),
	})

	c := NewConn(pipes.Conn1(), ConnOpts{})
	require.NoError(t, c.Handshake())
	defer c.Close()

	req, res := &fasthttp.Request{}, &fasthttp.Response{}
	for i := range 3000 {
		body := bytes.Repeat([]byte{byte(i)}, 1000)

		req.Reset()
		res.Reset()
		req.SetRequestURI("http://localhost/")
		req.Header.SetMethod(fasthttp.MethodPost)
		req.SetBody(body)

		err := roundTrip(c, time.Duration(i%300)*time.Microsecond+1, req, res)
		if err == nil {
			require.Equal(t, body, res.Body())
		} else {
			require.ErrorIs(t, err, ErrRequestCanceled)
		}
	}
	require.False(t, c.Closed(), "connection failed: %v", c.LastErr())
}

func roundTrip(c *Conn, timeout time.Duration, req *fasthttp.Request, res *fasthttp.Response) error {
	client := createClient(&Dialer{}, ClientOpts{MaxResponseTime: timeout})
	client.conns.PushBack(c)
	_, err := client.RoundTrip(nil, req, res)

	return err
}

func headerBlock(endStream bool, block ...byte) *Headers {
	h := AcquireFrame(FrameHeaders).(*Headers)
	h.SetEndHeaders(true)
	h.SetEndStream(endStream)
	h.AppendRawHeaders(block)

	return h
}
