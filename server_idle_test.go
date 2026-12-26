package http2

import (
	"bufio"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"
)

const testIdleTimeout = time.Second

// A connection is only idle while the server waits for the client. All of these
// take longer than the timeout.
func TestServerDoesNotCloseBusyConnection(t *testing.T) {
	const steps = 10
	body := testBody(int(defaultWindowSize) + steps)

	for name, tc := range map[string]struct {
		handler fasthttp.RequestHandler
		client  func(c *headerPeer)
	}{
		"slow handler": {
			handler: func(*fasthttp.RequestCtx) { time.Sleep(5 * testIdleTimeout) },
			client: func(c *headerPeer) {
				c.get(1)
				require.Equal(t, FrameHeaders, c.next(1).Type())
			},
		},
		"slow stream": {
			handler: func(ctx *fasthttp.RequestCtx) {
				ctx.SetBodyStreamWriter(func(w *bufio.Writer) {
					for range 3 {
						_, _ = w.WriteString("tick")
						_ = w.Flush()
						time.Sleep(2 * testIdleTimeout)
					}
				})
			},
			client: func(c *headerPeer) {
				c.get(1)
				for !c.next(1).Flags().Has(FlagEndStream) {
				}
			},
		},
		"slow upload": {
			handler: func(*fasthttp.RequestCtx) {},
			client: func(c *headerPeer) {
				c.headers(1, FlagEndHeaders, request("/"))
				for i := range steps {
					time.Sleep(testIdleTimeout / 2)
					data := AcquireFrame(FrameData).(*Data)
					data.SetData([]byte("x"))
					data.SetEndStream(i == steps-1)
					c.write(1, data)
				}
				require.Equal(t, FrameHeaders, c.next(1).Type())
			},
		},
		"slow download, credit for the stream": {
			handler: func(ctx *fasthttp.RequestCtx) { ctx.SetBody(body) },
			client: func(c *headerPeer) {
				c.write(0, windowUpdate(steps))
				downloadSlowly(c, 1)
			},
		},
		"slow download, credit for the connection": {
			handler: func(ctx *fasthttp.RequestCtx) { ctx.SetBody(body) },
			client:  func(c *headerPeer) { downloadSlowly(c, 0) },
		},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				c := newIdlePeer(t, ServerConfig{PingInterval: -1}, tc.handler)
				if name == "slow download, credit for the stream" {
					settings := AcquireFrame(FrameSettings).(*Settings)
					settings.SetMaxWindowSize(uint32(defaultWindowSize))
					c.write(0, settings)
				}
				tc.client(c)

				requireIdleClose(t, c) // now it is idle
			})
		})
	}
}

// The client granted enough credit for all of the response before, so it doesn't
// send anything while it slowly receives the data.
func TestServerDoesNotCloseSlowDownload(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		body := testBody(3 << 19)
		c := newIdlePeer(t, ServerConfig{PingInterval: -1}, func(ctx *fasthttp.RequestCtx) { ctx.SetBody(body) })
		c.write(0, windowUpdate(1<<30))
		c.get(1)

		start, received := time.Now(), 0
		for end := false; !end; {
			fr := c.next(1)
			if fr.Type() == FrameData {
				received += fr.Len()
			}
			end = fr.Flags().Has(FlagEndStream)
			time.Sleep(testIdleTimeout / 20)
		}
		require.Equal(t, len(body), received)
		require.Greater(t, time.Since(start), 3*testIdleTimeout)
	})
}

// downloadSlowly gets a response that is larger than the window of the given
// stream, or of the connection, and grants the missing credit bit by bit.
func downloadSlowly(c *headerPeer, stream uint32) {
	c.get(1)
	for received := 0; ; {
		fr := c.next(1)
		if fr.Type() != FrameData {
			continue
		}
		if fr.Flags().Has(FlagEndStream) {
			return
		}
		if received += fr.Len(); received >= int(defaultWindowSize) {
			time.Sleep(testIdleTimeout / 2)
			c.write(stream, windowUpdate(1))
		}
	}
}

// The client is silent in all of these, so the connection is idle, even though
// some requests are not finished.
func TestServerClosesIdleConnection(t *testing.T) {
	large := testBody(2 * int(defaultWindowSize))

	for name, tc := range map[string]struct {
		handler fasthttp.RequestHandler
		client  func(c *headerPeer)
	}{
		"no request": {client: func(*headerPeer) {}},
		"after a request": {
			handler: func(*fasthttp.RequestCtx) {},
			client: func(c *headerPeer) {
				time.Sleep(testIdleTimeout / 2)
				c.get(1)
				for c.nextOnAnyStream().Type() == FramePing {
				}
			},
		},
		"incomplete request": {
			client: func(c *headerPeer) { c.headers(1, FlagEndHeaders, request("/")) },
		},
		"response waits for credit": {
			handler: func(ctx *fasthttp.RequestCtx) { ctx.SetBody(large) },
			client:  func(c *headerPeer) { c.get(1) },
		},
		"streamed response waits for credit": {
			handler: func(ctx *fasthttp.RequestCtx) {
				ctx.SetBodyStream(readerFunc(func(b []byte) (int, error) { return len(b), nil }), -1)
			},
			client: func(c *headerPeer) { c.get(1) },
		},
		"after GOAWAY of the server": {
			handler: func(*fasthttp.RequestCtx) {},
			client: func(c *headerPeer) {
				c.get(1)
				require.Equal(t, FrameHeaders, c.next(1).Type())
				c.headers(3, FlagEndHeaders, request("/"))
				c.write(1, AcquireFrame(FrameData)) // stream 1 is closed
			},
		},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				// The pings of the server don't mean that the client is active.
				c := newIdlePeer(t, ServerConfig{PingInterval: testIdleTimeout / 5}, tc.handler)
				tc.client(c)
				requireIdleClose(t, c)
			})
		})
	}
}

func newIdlePeer(t *testing.T, cnf ServerConfig, h fasthttp.RequestHandler) *headerPeer {
	t.Helper()

	s := &Server{s: &fasthttp.Server{Handler: h, IdleTimeout: testIdleTimeout}, cnf: cnf}
	c := &headerPeer{framePeer: servePeer(t, s, 0), enc: AcquireHPACK()}
	require.NoError(t, c.c.SetReadDeadline(time.Now().Add(time.Hour)))

	return c
}

// requireIdleClose checks that the server sends a GOAWAY and closes the connection
// when the timeout is over, not before and not much later.
func requireIdleClose(t *testing.T, c *headerPeer) {
	t.Helper()

	start, goAway := time.Now(), false
	for {
		fr, err := ReadFrameFrom(c.br)
		if err != nil {
			break
		}
		goAway = goAway || fr.Type() == FrameGoAway
	}

	require.True(t, goAway, "no GOAWAY")
	require.GreaterOrEqual(t, time.Since(start), testIdleTimeout)
	require.LessOrEqual(t, time.Since(start), 2*testIdleTimeout)
}
