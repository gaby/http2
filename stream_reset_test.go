package http2

import (
	"bufio"
	"net"
	"runtime"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"
	"github.com/valyala/fasthttp/fasthttputil"
)

// A server without a ReadTimeout has no request deadline, so a request whose
// body arrives after its headers must be served, not canceled.
func TestServerWithoutReadTimeoutWaitsForBody(t *testing.T) {
	s := &Server{
		s: &fasthttp.Server{
			Handler: func(ctx *fasthttp.RequestCtx) {
				ctx.SetBodyString("echo:" + string(ctx.PostBody()))
			},
		},
	}
	s.cnf.defaults()

	// An unwanted timeout only hits when the headers are queued before the server
	// starts handling streams. A single P makes that the usual order, but select
	// still picks at random between the headers and the timer. Try many connections.
	defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(1))
	for range 100 {
		pipes := fasthttputil.NewPipeConns()
		client := newFramePeer(t, pipes.Conn1())

		require.NoError(t, WritePreface(client.bw))
		client.write(0, AcquireFrame(FrameSettings))
		client.write(1, makeHeaders(1, AcquireHPACK(), true, false, map[string]string{
			string(StringAuthority): "localhost",
			string(StringMethod):    fasthttp.MethodPost,
			string(StringPath):      "/",
			string(StringScheme):    "https",
		}).Body())

		go func() { _ = s.ServeConn(pipes.Conn2()) }()

		time.Sleep(time.Millisecond) // the body is late

		body := AcquireFrame(FrameData).(*Data)
		body.SetData([]byte("hello"))
		body.SetEndStream(true)
		client.write(1, body)

		require.Equal(t, FrameHeaders, client.next(1).Type())
		require.Equal(t, "echo:hello", string(client.next(1).Body().(*Data).Data()))
		require.NoError(t, client.c.Close())
	}
}

func TestConnDoReturnsStreamResetError(t *testing.T) {
	// FlowControlError is fatal when the client detects it, but as a reset code
	// it only concerns the one stream.
	for _, code := range []ErrorCode{NoError, StreamCanceled, RefusedStreamError, FlowControlError} {
		t.Run(code.String(), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				c, server := newConnWithPeer(t)

				done := goDo(c, &fasthttp.Request{})
				require.Equal(t, FrameHeaders, server.next(1).Type())
				server.reset(1, code)

				requireStreamReset(t, waitDo(t, done), code)
				requireConnUsable(t, c, server)
			})
		})
	}
}

// framePeer drives one end of a connection frame by frame.
type framePeer struct {
	t  *testing.T
	c  net.Conn
	br *bufio.Reader
	bw *bufio.Writer
}

func newFramePeer(t *testing.T, c net.Conn) *framePeer {
	return &framePeer{t: t, c: c, br: bufio.NewReader(c), bw: bufio.NewWriter(c)}
}

func (p *framePeer) write(stream uint32, body Frame) {
	p.t.Helper()

	fr := AcquireFrameHeader()
	defer ReleaseFrameHeader(fr)
	fr.SetStream(stream)
	fr.SetBody(body)

	_, err := fr.WriteTo(p.bw)
	require.NoError(p.t, err)
	require.NoError(p.t, p.bw.Flush())
}

func (p *framePeer) reset(stream uint32, code ErrorCode) {
	p.t.Helper()

	rst := AcquireFrame(FrameResetStream).(*RstStream)
	rst.SetCode(code)
	p.write(stream, rst)
}

// respond sends a complete response without a body.
func (p *framePeer) respond(stream uint32) {
	p.t.Helper()

	h := AcquireFrame(FrameHeaders).(*Headers)
	h.SetEndHeaders(true)
	h.SetEndStream(true)
	h.AppendRawHeaders([]byte{0x88}) // :status: 200
	p.write(stream, h)
}

// next returns the next frame that is not about connection setup or flow
// control. It must belong to the given stream.
func (p *framePeer) next(stream uint32) *FrameHeader {
	p.t.Helper()

	for {
		fr, err := ReadFrameFrom(p.br)
		require.NoError(p.t, err)

		if fr.Type() == FrameSettings || fr.Type() == FrameWindowUpdate {
			continue
		}
		require.Equal(p.t, stream, fr.Stream(), "stream of %s frame", fr.Type())

		return fr
	}
}

// newConnWithPeer returns a client connection and the server end of it.
func newConnWithPeer(t *testing.T) (*Conn, *framePeer) {
	t.Helper()

	pipes := fasthttputil.NewPipeConns()
	server := newFramePeer(t, pipes.Conn2())
	server.write(0, AcquireFrame(FrameSettings))

	c := NewConn(pipes.Conn1(), ConnOpts{PingInterval: time.Hour, DisablePingChecking: true})
	require.NoError(t, c.Handshake())

	require.True(t, ReadPreface(server.br))

	t.Cleanup(func() {
		_ = server.c.Close()
		<-c.Done()
	})

	return c, server
}

func goDo(c *Conn, req *fasthttp.Request) <-chan error {
	req.SetRequestURI("https://localhost/")

	done := make(chan error, 1)
	go func() { done <- c.Do(req, &fasthttp.Response{}) }()

	return done
}

func waitDo(t *testing.T, done <-chan error) error {
	t.Helper()

	select {
	case err := <-done:
		return err
	case <-time.After(time.Minute):
		require.FailNow(t, "Do did not return")
		return nil
	}
}

func requireStreamReset(t *testing.T, err error, code ErrorCode) {
	t.Helper()

	var streamErr Error
	require.ErrorAs(t, err, &streamErr)
	require.True(t, streamErr.IsStreamError())
	require.Equal(t, code, streamErr.Code())
}

// requireConnUsable checks that the connection has no open stream after its
// first request and still serves a second one.
func requireConnUsable(t *testing.T, c *Conn, server *framePeer) {
	t.Helper()

	synctest.Wait()
	require.Zero(t, c.ActiveStreams())
	require.False(t, c.Closed())

	done := goDo(c, &fasthttp.Request{})
	require.Equal(t, FrameHeaders, server.next(3).Type())

	server.respond(3)

	require.NoError(t, waitDo(t, done))
}
