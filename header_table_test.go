package http2

import (
	"fmt"
	"io"
	"testing"
	"testing/synctest"

	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"
)

// All streams of a connection share the header table. Whatever happens to a
// request, its headers must go through the decoder, or the ones after it get the
// wrong values. That could give a request the headers of another user, when a
// proxy sends the requests of many users over one connection.
func TestServerKeepsHeaderTableInSync(t *testing.T) {
	// The table gets "x-user: other" first, and "x-user: me" in the part that is
	// easily missed. The next request refers to the latter by its index.
	other, me := indexed("x-user", "other"), indexed("x-user", "me")

	for name, unused := range map[string]func(c *headerPeer){
		"malformed request": func(c *headerPeer) {
			c.headers(1, FlagEndStream|FlagEndHeaders, request("/bad"), other, plain("X-Upper", "1"), me)
			c.requireReset(1, ProtocolError)
		},
		"malformed request in two frames": func(c *headerPeer) {
			c.headers(1, FlagEndStream, request("/bad"), other, plain("X-Upper", "1"))
			c.continuation(1, FlagEndHeaders, me)
			c.requireReset(1, ProtocolError)
		},
		"refused request": func(c *headerPeer) {
			c.headers(1, FlagEndHeaders, request("/first"), other)
			c.headers(3, FlagEndStream|FlagEndHeaders, request("/refused"), me)
			c.requireReset(3, RefusedStreamError)
			c.reset(1, StreamCanceled)
		},
		"refused request in two frames": func(c *headerPeer) {
			c.headers(1, FlagEndHeaders, request("/first"), other)
			c.headers(3, FlagEndStream, request("/refused"))
			c.requireReset(3, RefusedStreamError)
			c.continuation(3, FlagEndHeaders, me)
			c.reset(1, StreamCanceled)
		},
	} {
		t.Run(name, func(t *testing.T) {
			c, calls := newHeaderPeer(t, ServerConfig{MaxConcurrentStreams: 1})

			unused(c)
			c.headers(5, FlagEndStream|FlagEndHeaders, request("/next"), me)

			require.Equal(t, FrameHeaders, c.next(5).Type())
			require.Equal(t, "/next x-user=me", <-calls)
			require.Empty(t, calls, "an unused request was handled")
		})
	}
}

// If a part of the headers got lost, the connection has to end: there is no way
// to tell what the headers after that mean.
func TestServerClosesConnectionWhenHeadersAreLost(t *testing.T) {
	c, calls := newHeaderPeer(t, ServerConfig{})
	c.headers(1, FlagEndStream|FlagEndHeaders, request("/"))
	require.Equal(t, FrameHeaders, c.next(1).Type())
	<-calls

	c.continuation(1, FlagEndHeaders, indexed("x-user", "me"))
	require.Equal(t, FrameGoAway, c.next(0).Type())

	_, err := ReadFrameFrom(c.br)
	require.ErrorIs(t, err, io.EOF, "the connection is still open")
}

func TestServerDoesNotHandleRejectedRequest(t *testing.T) {
	for name, fields := range map[string][]testField{
		"no path":                     {plain(":method", "GET"), plain(":scheme", "https")},
		"two paths":                   {request("/"), plain(":path", "/admin")},
		"conflicting content lengths": {request("/"), plain("content-length", "0"), plain("content-length", "5")},
	} {
		t.Run(name, func(t *testing.T) {
			c, calls := newHeaderPeer(t, ServerConfig{})

			c.headers(1, FlagEndStream|FlagEndHeaders, fields...)
			c.requireReset(1, ProtocolError)

			c.headers(3, FlagEndStream|FlagEndHeaders, request("/next"))
			require.Equal(t, FrameHeaders, c.next(3).Type())
			require.Equal(t, "/next x-user=", <-calls)
		})
	}
}

func TestServerHandlesRequestAfterAllHeaders(t *testing.T) {
	c, calls := newHeaderPeer(t, ServerConfig{})

	c.headers(1, FlagEndStream, request("/"))
	c.continuation(1, FlagEndHeaders, plain("x-user", "me"))

	require.Equal(t, FrameHeaders, c.next(1).Type())
	require.Equal(t, "/ x-user=me", <-calls)
}

// A client may change the size of its header table between the headers and the
// trailers of a request. Go's client does when it gets the settings of the server
// in the meantime.
func TestServerAcceptsTableSizeUpdateInTrailers(t *testing.T) {
	c, calls := newHeaderPeer(t, ServerConfig{})

	c.headers(1, FlagEndHeaders, request("/"))
	c.write(1, headerBlock(true, append(tableSizeUpdate, encodeFields(c.enc, indexed("x-user", "me"))...)...))
	require.Equal(t, FrameHeaders, c.next(1).Type())
	require.Equal(t, "/ x-user=me", <-calls)

	c.headers(3, FlagEndStream|FlagEndHeaders, request("/next"), indexed("x-user", "me"))
	require.Equal(t, FrameHeaders, c.next(3).Type())
	require.Equal(t, "/next x-user=me", <-calls)
}

// The size may only change at the start of a header block, not in the middle.
func TestServerRejectsTableSizeUpdateInsideHeaders(t *testing.T) {
	c, calls := newHeaderPeer(t, ServerConfig{})

	c.headers(1, FlagEndStream, request("/"))
	cont := AcquireFrame(FrameContinuation).(*Continuation)
	cont.SetHeader(append(tableSizeUpdate, encodeFields(c.enc, indexed("x-user", "me"))...))
	cont.SetEndHeaders(true)
	c.write(1, cont)

	fr := c.next(0)
	require.Equal(t, FrameGoAway, fr.Type())
	require.Equal(t, CompressionError, fr.Body().(*GoAway).Code())
	require.Empty(t, calls)
}

func TestConnKeepsHeaderTableInSync(t *testing.T) {
	for name, block := range map[string]func(enc *HPACK) Frame{
		"malformed response": func(enc *HPACK) Frame {
			return headerBlock(true, encodeFields(enc, plain(":status", "x"), indexed("x-user", "me"))...)
		},
		"push promise": func(enc *HPACK) Frame {
			pp := AcquireFrame(FramePushPromise).(*PushPromise)
			pp.SetStream(2)
			pp.SetEndHeaders(true)
			pp.SetHeader(encodeFields(enc, request("/pushed"), indexed("x-user", "me")))

			return pp
		},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				c, server := newConnWithPeer(t)
				enc := AcquireHPACK()

				first := goDo(c, &fasthttp.Request{})
				require.Equal(t, FrameHeaders, server.next(1).Type())
				server.write(1, block(enc))
				if name == "push promise" {
					server.write(1, headerBlock(true, encodeFields(enc, plain(":status", "200"))...))
					require.NoError(t, waitDo(t, first))
				} else {
					require.Error(t, waitDo(t, first))
				}

				res := &fasthttp.Response{}
				req := &fasthttp.Request{}
				req.SetRequestURI("https://localhost/")
				second := make(chan error, 1)
				go func() { second <- c.Do(req, res) }()
				require.Equal(t, FrameHeaders, server.next(3).Type())
				server.write(3, headerBlock(true, encodeFields(enc, plain(":status", "200"), indexed("x-user", "me"))...))
				require.NoError(t, waitDo(t, second))
				require.Equal(t, "me", string(res.Header.Peek("x-user")))
			})
		})
	}
}

func TestConnClosesWhenHeadersCannotBeDecoded(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, server := newConnWithPeer(t)

		done := goDo(c, &fasthttp.Request{})
		require.Equal(t, FrameHeaders, server.next(1).Type())
		server.write(1, headerBlock(true, 0x88, 0x80|100)) // there is no entry 100

		require.ErrorIs(t, waitDo(t, done), CompressionError)
		synctest.Wait()
		require.True(t, c.Closed())
		require.ErrorIs(t, c.LastErr(), CompressionError)
	})
}

// testField is a header field, or the pseudo-header fields of a request.
type testField struct {
	key, value string
	path       string
	index      bool // add it to the header table, or refer to it if it is there
}

func plain(key, value string) testField   { return testField{key: key, value: value} }
func indexed(key, value string) testField { return testField{key: key, value: value, index: true} }
func request(path string) testField       { return testField{path: path} }

// tableSizeUpdate sets the size of the header table to 4096, which is the default.
var tableSizeUpdate = []byte{0x3f, 0xe1, 0x1f}

func encodeFields(enc *HPACK, fields ...testField) (block []byte) {
	hf := AcquireHeaderField()
	defer ReleaseHeaderField(hf)

	for _, f := range fields {
		if f.path != "" {
			block = append(block, encodeFields(enc,
				plain(":method", "GET"), plain(":scheme", "https"), plain(":authority", "localhost"), plain(":path", f.path))...)
			continue
		}
		hf.Set(f.key, f.value)
		block = enc.AppendHeader(block, hf, f.index)
	}

	return block
}

// headerPeer is a client that encodes headers with one table for the connection.
type headerPeer struct {
	*framePeer
	enc *HPACK
}

// newHeaderPeer returns a client, and the path and x-user header of each request
// that the server handles.
func newHeaderPeer(t *testing.T, cnf ServerConfig) (*headerPeer, <-chan string) {
	t.Helper()

	calls := make(chan string, 10)
	_, client := newHandlerAndPeer(t, cnf, 0, func(ctx *fasthttp.RequestCtx) {
		calls <- fmt.Sprintf("%s x-user=%s", ctx.Path(), ctx.Request.Header.Peek("x-user"))
	})

	return &headerPeer{framePeer: client, enc: AcquireHPACK()}, calls
}

func (p *headerPeer) headers(stream uint32, flags FrameFlags, fields ...testField) {
	p.t.Helper()

	h := headerBlock(flags.Has(FlagEndStream), encodeFields(p.enc, fields...)...)
	h.SetEndHeaders(flags.Has(FlagEndHeaders))
	p.write(stream, h)
}

func (p *headerPeer) continuation(stream uint32, flags FrameFlags, fields ...testField) {
	p.t.Helper()

	c := AcquireFrame(FrameContinuation).(*Continuation)
	c.SetHeader(encodeFields(p.enc, fields...))
	c.SetEndHeaders(flags.Has(FlagEndHeaders))
	p.write(stream, c)
}

func (p *headerPeer) requireReset(stream uint32, code ErrorCode) {
	p.t.Helper()

	fr := p.next(stream)
	require.Equal(p.t, FrameResetStream, fr.Type())
	require.Equal(p.t, code, fr.Body().(*RstStream).Code())
}
