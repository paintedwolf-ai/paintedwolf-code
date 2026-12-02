package ollama

import (
	"context"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"testing/synctest"

	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/llm/modelinfo"
	"github.com/lycaon/lycaon/internal/testutil"
)

// A ctx check at the top of the read loop cannot release a goroutine already
// parked handing a chunk to the consumer; the send must observe cancellation.
func TestOllamaDecoderReleasesAbandonedStream(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()

		body := newLineReader(
			`{"message":{"content":"one"},"done":false}`,
			`{"message":{"content":"two"},"done":false}`,
			`{"message":{"content":"three"},"done":false}`,
		)

		ch := decodeOllamaStream(ctx, body, "desktop", "model", 8192, nil, nil)
		if _, ok := <-ch; !ok {
			t.Fatal("expected at least one decoded chunk")
		}
		cancel()
		synctest.Wait()
		assertStreamClosed(t, ch, "ollama decoder")
	})
}

func TestOllamaStreamClosesResponseBeforeTerminalChunk(t *testing.T) {
	for _, terminal := range []struct {
		name, reply string
		isError     bool
	}{
		{"done", `{"done":true}`, false},
		{"error", `{"error":"provider failed"}`, true},
	} {
		t.Run(terminal.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				body := &gatedStreamBody{
					Reader:  strings.NewReader(terminal.reply + "\n"),
					closing: make(chan struct{}),
					release: make(chan struct{}),
				}
				release := sync.OnceFunc(func() { close(body.release) })
				defer release()
				p := New("fixture", "http://unused", "", []modelinfo.Entry{{ID: "model", ContextLength: 8192}})
				p.streamClient = &http.Client{Transport: gatedStreamTransport{body}}
				stream, err := p.Stream(t.Context(), smallRequest("model"))
				testutil.FailErr(t, "start stream", err)
				synctest.Wait()
				select {
				case <-stream:
					t.Fatal("stream delivered its terminal event before closing the response")
				default:
				}
				select {
				case <-body.closing:
				default:
					t.Fatal("stream did not begin closing its response")
				}
				release()
				chunk, ok := <-stream
				if !ok || !chunk.Done || (chunk.Err != nil) != terminal.isError {
					t.Fatalf("terminal chunk = %+v, received = %t", chunk, ok)
				}
				if _, ok := <-stream; ok {
					t.Fatal("stream sent another chunk after its terminal event")
				}
			})
		})
	}
}

type gatedStreamBody struct {
	io.Reader
	closing chan struct{}
	release chan struct{}
}

func (b *gatedStreamBody) Close() error {
	close(b.closing)
	<-b.release
	return nil
}

type gatedStreamTransport struct{ body *gatedStreamBody }

func (t gatedStreamTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	var body io.ReadCloser = io.NopCloser(strings.NewReader(`{"models":[]}`))
	if req.URL.Path == "/api/chat" {
		body = t.body
	}
	return &http.Response{StatusCode: http.StatusOK, Body: body}, nil
}

// assertStreamClosed runs once every goroutine in the bubble is blocked, so a
// producer that observed cancellation has closed the stream by now.
func assertStreamClosed(t *testing.T, ch <-chan modelcall.StreamChunk, what string) {
	t.Helper()
	select {
	case chunk, ok := <-ch:
		if ok {
			t.Fatalf("%s: producer was stranded on a send after the consumer abandoned the stream (delivered %+v)", what, chunk)
		}
	default:
		t.Fatalf("%s: stream neither closed nor delivered after abandonment", what)
	}
}

// newLineReader serves newline-delimited payloads one line per Read, the way a
// live HTTP body arrives. The decoder parks handing over the second chunk and
// never reaches the end, so the exit under test is attributable to the send.
func newLineReader(lines ...string) *lineReader {
	return &lineReader{lines: lines}
}

type lineReader struct {
	lines []string
	buf   []byte
}

func (r *lineReader) Read(p []byte) (int, error) {
	if len(r.buf) == 0 {
		if len(r.lines) == 0 {
			return 0, io.EOF
		}
		r.buf = []byte(r.lines[0] + "\n")
		r.lines = r.lines[1:]
	}
	n := copy(p, r.buf)
	r.buf = r.buf[n:]
	return n, nil
}
