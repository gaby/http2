package http2

import (
	"bufio"
	"bytes"
	"fmt"
	"io"
	"log"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"testing/iotest"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"
)

func TestServerHandlesRequestsInParallel(t *testing.T) {
	const requests = 10

	started := make(chan struct{}, requests)
	release := make(chan struct{})
	c := newParallelPeer(t, ServerConfig{}, func(*fasthttp.RequestCtx) {
		started <- struct{}{}
		<-release
	})

	for i := range requests {
		c.get(uint32(2*i + 1))
	}
	for range requests {
		requireReceive(t, started, "the handlers don't run at the same time")
	}
	close(release)

	for range requests {
		require.Equal(t, FrameHeaders, c.nextOnAnyStream().Type())
	}
}

func TestServerAnswersWhileAnotherResponseIsStreamed(t *testing.T) {
	release := make(chan struct{})
	c := newParallelPeer(t, ServerConfig{}, func(ctx *fasthttp.RequestCtx) {
		if string(ctx.Path()) != "/stream" {
			return
		}
		ctx.SetBodyStreamWriter(func(w *bufio.Writer) {
			_, _ = w.WriteString("first")
			_ = w.Flush()
			<-release
		})
	})
	defer close(release)

	c.headers(1, FlagEndStream|FlagEndHeaders, request("/stream"))
	require.Equal(t, FrameHeaders, c.next(1).Type())
	require.Equal(t, "first", string(c.next(1).Body().(*Data).Data()))

	c.headers(3, FlagEndStream|FlagEndHeaders, request("/"))
	require.Equal(t, FrameHeaders, c.next(3).Type())
}

// Responses share the header table of the connection, so their headers have to be
// sent in the order in which they were encoded.
func TestServerEncodesParallelResponsesInOrder(t *testing.T) {
	started, release := make(chan struct{}), make(chan struct{})
	c := newParallelPeer(t, ServerConfig{}, func(ctx *fasthttp.RequestCtx) {
		status, _ := strconv.Atoi(string(ctx.Path()[1:]))
		ctx.SetStatusCode(status) // goes into the header table

		started <- struct{}{}
		<-release
	})

	dec, hf := AcquireHPACK(), AcquireHeaderField()
	for round := range 70 {
		const requests = 50
		id := func(i int) uint32 { return uint32(2*(round*requests+i) + 1) }
		// Every round adds new entries to the table, which the other responses of
		// the round refer to.
		status := func(i int) string { return strconv.Itoa(210 + 10*round + i%10) }

		for i := range requests {
			c.headers(id(i), FlagEndStream|FlagEndHeaders, request("/"+status(i)))
		}

		// Let all handlers finish at the same moment.
		for range requests {
			<-started
		}
		for range requests {
			release <- struct{}{}
		}

		for range requests {
			fr := c.nextOnAnyStream()
			require.Equal(t, FrameHeaders, fr.Type())
			_, err := dec.Next(hf, fr.Body().(*Headers).Headers())
			require.NoError(t, err)
			require.Equal(t, status(int(fr.Stream()-id(0))/2), hf.Value(), "status on stream %d", fr.Stream())
		}
	}
}

// The IDs of pushed streams must increase, and their headers use the same table.
func TestServerSendsParallelPushPromisesInOrder(t *testing.T) {
	const requests = 50

	started, release := make(chan struct{}), make(chan struct{})
	c := newParallelPeer(t, ServerConfig{}, func(ctx *fasthttp.RequestCtx) {
		push := ctx.UserValue(PusherUserValueKey).(func(method, path string))
		started <- struct{}{}
		<-release
		for i := range 5 {
			push("GET", fmt.Sprintf("%s/%d", ctx.Path(), i))
		}
	})
	settings := AcquireFrame(FrameSettings).(*Settings)
	settings.SetPush(true)
	c.write(0, settings)

	for i := range requests {
		c.headers(uint32(2*i+1), FlagEndStream|FlagEndHeaders, request("/"+strconv.Itoa(i)))
	}
	for range requests {
		<-started
	}
	close(release)

	dec, hf, last := AcquireHPACK(), AcquireHeaderField(), uint32(0)
	for responses := 0; responses < requests; {
		fr := c.nextOnAnyStream()
		block := []byte(nil)
		if pp, ok := fr.Body().(*PushPromise); ok {
			require.Greater(t, pp.Stream(), last, "promised stream")
			last = pp.Stream()
			block = pp.header
		} else {
			responses++
			block = fr.Body().(*Headers).Headers()
		}

		var err error
		for len(block) > 0 {
			block, err = dec.Next(hf, block)
			require.NoError(t, err)
			if hf.Key() == ":path" {
				require.True(t, strings.HasPrefix(hf.Value(), fmt.Sprintf("/%d/", (fr.Stream()-1)/2)), "%s pushed on stream %d", hf.Value(), fr.Stream())
			}
		}
	}
	require.EqualValues(t, 2*5*requests, last)
}

// A client that waits for a response before it sends the next request never has
// more than one open stream, however fast it is.
func TestServerFreesStreamBeforeResponseEnds(t *testing.T) {
	for name, handler := range map[string]fasthttp.RequestHandler{
		"no body": func(*fasthttp.RequestCtx) {},
		"body":    func(ctx *fasthttp.RequestCtx) { ctx.SetBodyString("hello") },
		"trailers": func(ctx *fasthttp.RequestCtx) {
			ctx.SetBodyString("hello")
			ctx.SetUserValue(TrailerUserValueKey, map[string]string{"x-end": "1"})
		},
	} {
		t.Run(name, func(t *testing.T) {
			c := newParallelPeer(t, ServerConfig{MaxConcurrentStreams: 1}, handler)

			for id := uint32(1); id < 1000; id += 2 {
				c.get(id)
				for {
					fr := c.next(id)
					require.NotEqual(t, FrameResetStream, fr.Type(), "stream %d was refused", id)
					if fr.Flags().Has(FlagEndStream) {
						break
					}
				}
			}
		})
	}
}

// Canceling a request frees its stream, but its handler goes on. If that didn't
// count, a client could start any number of handlers (CVE-2023-44487).
func TestServerLimitsHandlersOfCanceledRequests(t *testing.T) {
	const limit = 5

	var running atomic.Int32
	release := make(chan struct{})
	c := newParallelPeer(t, ServerConfig{MaxConcurrentStreams: limit}, func(ctx *fasthttp.RequestCtx) {
		if string(ctx.Path()) == "/slow" {
			running.Add(1)
			defer running.Add(-1)
			<-release
		}
	})

	for id := uint32(1); id < 100; id += 2 {
		c.headers(id, FlagEndStream|FlagEndHeaders, request("/slow"))
		c.reset(id, StreamCanceled)
	}
	c.ping()
	require.Eventually(t, func() bool { return running.Load() == limit }, 5*time.Second, time.Millisecond)
	time.Sleep(20 * time.Millisecond)
	require.EqualValues(t, limit, running.Load())

	// The connection works again once the handlers are done.
	close(release)
	require.Eventually(t, func() bool { return running.Load() == 0 }, 5*time.Second, time.Millisecond)
	c.ping()
	c.get(101)
	require.Equal(t, FrameHeaders, c.next(101).Type())
}

func TestServerKeepsCanceledRequestUntilHandlerReturns(t *testing.T) {
	contexts := make(chan *fasthttp.RequestCtx, 10)
	release := make(chan struct{})
	paths := make(chan string, 1)
	c := newParallelPeer(t, ServerConfig{}, func(ctx *fasthttp.RequestCtx) {
		contexts <- ctx
		if string(ctx.Path()) == "/slow" {
			<-release
			paths <- string(ctx.Path())
			ctx.SetBodyString("nobody wants this")
		}
	})

	c.headers(1, FlagEndStream|FlagEndHeaders, request("/slow"))
	canceled := requireReceive(t, contexts, "the handler didn't start")
	c.reset(1, StreamCanceled)

	for id := uint32(3); id < 20; id += 2 {
		c.get(id)
		require.Equal(t, FrameHeaders, c.next(id).Type())
		require.NotSame(t, canceled, <-contexts, "the context is used by two requests")
	}

	// Nothing may be sent on the canceled stream.
	close(release)
	require.Equal(t, "/slow", requireReceive(t, paths, "the handler didn't return"))
	time.Sleep(20 * time.Millisecond)
	c.ping()
}

func TestServerStopsStreamingWhenClientIsGone(t *testing.T) {
	for name, leave := range map[string]func(c *headerPeer){
		"request canceled":  func(c *headerPeer) { c.reset(1, StreamCanceled) },
		"connection closed": func(c *headerPeer) { _ = c.c.Close() },
	} {
		t.Run(name, func(t *testing.T) {
			stopped := make(chan struct{}, 1)
			c := newParallelPeer(t, ServerConfig{}, func(ctx *fasthttp.RequestCtx) {
				ctx.SetBodyStreamWriter(func(w *bufio.Writer) {
					defer func() { stopped <- struct{}{} }()
					for w.Flush() == nil {
						_, _ = w.WriteString("tick")
						time.Sleep(time.Millisecond)
					}
				})
			})

			c.get(1)
			require.Equal(t, FrameHeaders, c.next(1).Type())
			go c.discard()
			leave(c)

			requireReceive(t, stopped, "the response is still being streamed")
		})
	}
}

func TestServerSurvivesPanicInHandler(t *testing.T) {
	c := newParallelPeer(t, ServerConfig{Logger: log.New(io.Discard, "", 0)}, func(ctx *fasthttp.RequestCtx) {
		switch string(ctx.Path()) {
		case "/panic":
			ctx.SetBodyString("half done")
			panic("handler")
		case "/panic-in-body":
			ctx.SetBodyStream(panicReader{}, -1)
		}
	})

	c.headers(1, FlagEndStream|FlagEndHeaders, request("/panic"))
	fr := c.next(1)
	require.Equal(t, FrameHeaders, fr.Type())
	require.True(t, fr.Flags().Has(FlagEndStream))
	require.Equal(t, "500", statusOf(t, fr))

	c.headers(3, FlagEndStream|FlagEndHeaders, request("/panic-in-body"))
	require.Equal(t, FrameHeaders, c.next(3).Type())
	c.requireReset(3, InternalError)

	c.get(5)
	require.Equal(t, FrameHeaders, c.next(5).Type())
}

// ReadTimeout is the time to receive a request, not to handle it.
func TestServerDoesNotApplyReadTimeoutToHandler(t *testing.T) {
	s := &Server{s: &fasthttp.Server{
		ReadTimeout: 20 * time.Millisecond,
		Handler:     func(*fasthttp.RequestCtx) { time.Sleep(100 * time.Millisecond) },
	}}
	c := &headerPeer{framePeer: servePeer(t, s, 0), enc: AcquireHPACK()}

	c.get(1)
	require.Equal(t, FrameHeaders, c.next(1).Type())

	// It still applies to a request that doesn't arrive.
	c.headers(3, FlagEndHeaders, request("/"))
	c.requireReset(3, StreamCanceled)
}

// The client announces that it won't send more requests, or the server refuses to
// take more. Both leave the requests that were already sent.
func TestServerFinishesRequestsBeforeClosing(t *testing.T) {
	for name, end := range map[string]func(c *headerPeer){
		"client sends GOAWAY": func(c *headerPeer) {
			c.write(0, AcquireFrame(FrameGoAway))
		},
		"server sends GOAWAY": func(c *headerPeer) {
			c.write(1, AcquireFrame(FrameData)) // stream 1 is closed
			require.Equal(t, FrameGoAway, c.next(0).Type())
		},
	} {
		t.Run(name, func(t *testing.T) {
			started := make(chan struct{}, 2)
			release := make(chan struct{})
			c := newParallelPeer(t, ServerConfig{}, func(ctx *fasthttp.RequestCtx) {
				if string(ctx.Path()) == "/slow" {
					started <- struct{}{}
					<-release
				}
			})
			c.get(1)
			require.Equal(t, FrameHeaders, c.next(1).Type())
			c.headers(3, FlagEndStream|FlagEndHeaders, request("/slow"))
			c.headers(5, FlagEndStream|FlagEndHeaders, request("/slow"))
			requireReceive(t, started, "the first handler didn't start")
			requireReceive(t, started, "the second handler didn't start")

			end(c)
			time.Sleep(20 * time.Millisecond)
			close(release)

			require.Equal(t, FrameHeaders, c.nextOnAnyStream().Type())
			require.Equal(t, FrameHeaders, c.nextOnAnyStream().Type())
			_, err := ReadFrameFrom(c.br)
			require.ErrorIs(t, err, io.EOF)
		})
	}
}

func newParallelPeer(t *testing.T, cnf ServerConfig, h fasthttp.RequestHandler) *headerPeer {
	t.Helper()

	_, client := newHandlerAndPeer(t, cnf, 0, h)

	return &headerPeer{framePeer: client, enc: AcquireHPACK()}
}

// get sends a request with the header table of the peer.
func (p *headerPeer) get(stream uint32) {
	p.t.Helper()

	p.headers(stream, FlagEndStream|FlagEndHeaders, request("/"))
}

// ping makes sure that the server handled what was sent before, and that it sent
// nothing but refusals in the meantime.
func (p *headerPeer) ping() {
	p.t.Helper()

	p.write(0, AcquireFrame(FramePing))
	for {
		fr := p.nextOnAnyStream()
		if fr.Type() == FramePing {
			return
		}
		rst, ok := fr.Body().(*RstStream)
		require.True(p.t, ok, "unexpected %s on stream %d", fr.Type(), fr.Stream())
		require.Equal(p.t, RefusedStreamError, rst.Code())
	}
}

func (p *framePeer) nextOnAnyStream() *FrameHeader {
	p.t.Helper()

	for {
		fr, err := ReadFrameFrom(p.br)
		require.NoError(p.t, err)

		if fr.Type() != FrameSettings && fr.Type() != FrameWindowUpdate {
			return fr
		}
	}
}

func (p *framePeer) discard() {
	for {
		if _, err := ReadFrameFrom(p.br); err != nil {
			return
		}
	}
}

func statusOf(t *testing.T, fr *FrameHeader) string {
	t.Helper()

	hf := AcquireHeaderField()
	_, err := AcquireHPACK().Next(hf, fr.Body().(*Headers).Headers())
	require.NoError(t, err)
	require.Equal(t, ":status", hf.Key())

	return hf.Value()
}

func requireReceive[T any](t *testing.T, ch <-chan T, msg string) (v T) {
	t.Helper()

	select {
	case v = <-ch:
	case <-time.After(5 * time.Second):
		require.FailNow(t, fmt.Sprintf("timeout: %s", msg))
	}

	return v
}

func TestServerEndsStreamedResponses(t *testing.T) {
	trailers := map[string]string{"x-end": "1"}
	large := testBody(3 * int(defaultWindowSize))

	for name, tc := range map[string]struct {
		handler  fasthttp.RequestHandler
		body     string
		trailers bool
	}{
		"writer": {
			handler: func(ctx *fasthttp.RequestCtx) {
				ctx.SetBodyStreamWriter(func(w *bufio.Writer) {
					_, _ = w.WriteString("one")
					_ = w.Flush()
					_, _ = w.WriteString("two")
				})
			},
			body: "onetwo",
		},
		"reader of unknown length": {
			handler: func(ctx *fasthttp.RequestCtx) {
				ctx.SetBodyStream(io.MultiReader(strings.NewReader("one"), strings.NewReader("two")), -1)
			},
			body: "onetwo",
		},
		"reader that returns data with EOF": {
			handler: func(ctx *fasthttp.RequestCtx) {
				ctx.SetBodyStream(iotest.DataErrReader(struct{ io.Reader }{strings.NewReader("onetwo")}), -1)
			},
			body: "onetwo",
		},
		"reader of known length with trailers": {
			handler: func(ctx *fasthttp.RequestCtx) {
				ctx.SetBodyStream(strings.NewReader("onetwo"), 6)
				ctx.SetUserValue(TrailerUserValueKey, trailers)
			},
			body:     "onetwo",
			trailers: true,
		},
		"larger than the window": {
			handler: func(ctx *fasthttp.RequestCtx) { ctx.SetBodyStream(bytes.NewReader(large), -1) },
			body:    string(large),
		},
		"body larger than the window with trailers": {
			handler: func(ctx *fasthttp.RequestCtx) {
				ctx.SetBody(large)
				ctx.SetUserValue(TrailerUserValueKey, trailers)
			},
			body:     string(large),
			trailers: true,
		},
	} {
		t.Run(name, func(t *testing.T) {
			c := newParallelPeer(t, ServerConfig{}, tc.handler)
			c.get(1)
			require.Equal(t, FrameHeaders, c.next(1).Type())

			var body []byte
			for {
				fr := c.next(1)
				if data, ok := fr.Body().(*Data); ok {
					body = append(body, data.Data()...)
					if len(data.Data()) > 0 {
						c.write(0, windowUpdate(len(data.Data())))
					}
				}
				if fr.Flags().Has(FlagEndStream) {
					require.Equal(t, tc.trailers, fr.Type() == FrameHeaders, "trailers")
					break
				}
			}
			require.True(t, tc.body == string(body), "got %d bytes, want %d", len(body), len(tc.body))
		})
	}
}

// The trailers end the response, so they must not overtake the last of the data
// when the client grants the credit for it.
func TestServerSendsTrailersAfterBody(t *testing.T) {
	body := testBody(int(defaultWindowSize) + 1)
	c := newParallelPeer(t, ServerConfig{}, func(ctx *fasthttp.RequestCtx) {
		ctx.SetBody(body)
		ctx.SetUserValue(TrailerUserValueKey, map[string]string{"x-end": "1"})
	})

	for id := uint32(1); id < 1000; id += 2 {
		c.get(id)
		require.Equal(t, FrameHeaders, c.next(id).Type())

		received := 0
		for {
			fr := c.next(id)
			if fr.Type() == FrameHeaders {
				break
			}
			if received += fr.Len(); received == int(defaultWindowSize) {
				c.write(id, windowUpdate(1))
				c.write(0, windowUpdate(received+1)) // sends the last byte
			}
		}
		require.Equal(t, len(body), received, "stream %d", id)
	}
}

// The client must not take a part of a response for all of it.
func TestServerResetsStreamWhenBodyCannotBeRead(t *testing.T) {
	c := newParallelPeer(t, ServerConfig{}, func(ctx *fasthttp.RequestCtx) {
		ctx.SetBodyStream(io.MultiReader(strings.NewReader("part"), iotest.ErrReader(io.ErrUnexpectedEOF)), -1)
	})

	c.get(1)
	require.Equal(t, FrameHeaders, c.next(1).Type())
	require.Equal(t, "part", string(c.next(1).Body().(*Data).Data()))
	c.requireReset(1, InternalError)
}

// A streamed response is produced as fast as the client takes it, not kept in memory.
func TestServerPausesStreamWhenClientStopsReading(t *testing.T) {
	var produced atomic.Int64
	c := newParallelPeer(t, ServerConfig{}, func(ctx *fasthttp.RequestCtx) {
		ctx.SetBodyStream(readerFunc(func(b []byte) (int, error) {
			produced.Add(int64(len(b)))
			return len(b), nil
		}), -1)
	})

	c.get(1)
	require.Equal(t, FrameHeaders, c.next(1).Type())
	for received := 0; received < int(defaultWindowSize); {
		received += c.next(1).Len()
	}
	time.Sleep(50 * time.Millisecond) // there is no credit left
	require.Less(t, produced.Load(), int64(4*defaultWindowSize))
}

type readerFunc func([]byte) (int, error)

func (f readerFunc) Read(b []byte) (int, error) { return f(b) }
