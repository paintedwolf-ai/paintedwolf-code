package openaicompat

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/llm/failure"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/llm/modelinfo"
	"github.com/lycaon/lycaon/internal/llm/providerretry"
	"github.com/lycaon/lycaon/internal/noticeerr"
	"github.com/lycaon/lycaon/internal/testutil"
	wire "github.com/lycaon/lycaon/pkg/api"
)

type interruptedResponseReader struct{ err error }

func (r interruptedResponseReader) Read([]byte) (int, error) { return 0, r.err }

func TestOpenAIInterruptedResponsePreservesPartialOutputAndCause(t *testing.T) {
	transportErr := &net.OpError{Op: "read", Net: "tcp", Err: context.DeadlineExceeded}
	for _, cause := range []error{transportErr, io.EOF} {
		t.Run(cause.Error(), func(t *testing.T) {
			body := io.MultiReader(strings.NewReader("data: {\"choices\":[{\"delta\":{\"content\":\"Partial response\"}}]}\n\n"), interruptedResponseReader{cause})
			provider := &Provider{id: "fixture"}
			stream, err := provider.streamChatCompletionFromResponse(t.Context(), modelcall.CompletionRequest{Model: "model"}, &http.Response{Body: io.NopCloser(body)}, 0)
			testutil.FailErr(t, "open interrupted response", err)
			var content string
			var terminal error
			for chunk := range stream {
				content += chunk.Content
				if chunk.Err != nil {
					if !chunk.Done {
						t.Fatal("interrupted response did not terminate the stream")
					}
					terminal = chunk.Err
				}
			}
			response, ok := failure.AsProviderResponseInterrupted(terminal)
			if !ok || response.ProviderID != "fixture" || response.Model != "model" || content != "Partial response" {
				t.Fatalf("lost interrupted response evidence: content=%q error=%v", content, terminal)
			}
			code, coded := noticeerr.CodeOf(terminal)
			if !coded || code != wire.NoticeCodeProviderResponseInterrupted {
				t.Fatalf("missing durable response failure code: %q", code)
			}
			want := cause
			if errors.Is(cause, io.EOF) {
				want = io.ErrUnexpectedEOF
			}
			if !errors.Is(terminal, want) {
				t.Fatalf("lost transport cause: %v", terminal)
			}
		})
	}
}

func TestOpenAIEmptyStreamRetainsWireTerminalFact(t *testing.T) {
	for _, test := range []struct {
		name, body string
		terminal   bool
	}{
		{"terminal", "data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n", true},
		{"interrupted", "data: {\"choices\":[{\"delta\":{}}]}\n\n", false},
	} {
		t.Run(test.name, func(t *testing.T) {
			provider := &Provider{id: "fixture"}
			stream, err := provider.streamChatCompletionFromResponse(t.Context(), modelcall.CompletionRequest{Model: "model"}, &http.Response{Body: io.NopCloser(strings.NewReader(test.body))}, 0)
			testutil.FailErr(t, "read empty stream", err)
			_, _, err = modelcall.CollectStream(stream)
			empty, ok := failure.AsProviderEmptyCompletion(err)
			if !ok || empty.Terminal != test.terminal {
				t.Fatalf("terminal=%v error=%+v", test.terminal, err)
			}
		})
	}
}

func TestOpenAIStreamErrorFrameEndsTheStreamWithTheProviderError(t *testing.T) {
	body := "data: {\"choices\":[{\"delta\":{\"content\":\"Partial \"}}]}\n\n" +
		"data: {\"choices\":[{\"delta\":{\"content\":\"response\"}}]}\n\n" +
		"data: {\"error\":{\"message\":\"upstream overloaded\",\"type\":\"server_error\",\"code\":502}}\n\n"
	provider := &Provider{id: "fixture"}
	stream, err := provider.streamChatCompletionFromResponse(t.Context(), modelcall.CompletionRequest{Model: "model"}, &http.Response{Body: io.NopCloser(strings.NewReader(body))}, 0)
	testutil.FailErr(t, "open stream", err)
	var content string
	var terminal error
	for chunk := range stream {
		if terminal != nil {
			t.Fatalf("chunk after the error frame: %+v", chunk)
		}
		content += chunk.Content
		if chunk.Err != nil {
			if !chunk.Done {
				t.Fatal("error frame did not terminate the stream")
			}
			terminal = chunk.Err
		}
	}
	if content != "Partial response" {
		t.Fatalf("content = %q, want the frames before the error", content)
	}
	var frame *providerretry.ProviderStreamError
	if !errors.As(terminal, &frame) || frame.Type != "server_error" || frame.Code != "502" || frame.Message != "upstream overloaded" {
		t.Fatalf("terminal = %v, want the provider's stream error fields", terminal)
	}
	interrupted, ok := failure.AsProviderResponseInterrupted(terminal)
	if !ok || interrupted.ProviderID != "fixture" || interrupted.Model != "model" {
		t.Fatalf("terminal = %v, want an interrupted response for fixture/model", terminal)
	}
}

func abortResponseMidBody(t *testing.T, w http.ResponseWriter, contentType, partial string) {
	t.Helper()
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Content-Length", "4096")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(partial))
	if flusher, ok := w.(http.Flusher); ok {
		flusher.Flush()
	}
	if hijacker, ok := w.(http.Hijacker); ok {
		if conn, _, err := hijacker.Hijack(); err == nil {
			if tcp, ok := conn.(*net.TCPConn); ok {
				_ = tcp.SetLinger(0)
			}
			_ = conn.Close()
		}
	}
}

func TestOpenAIHTTPServerInterruptedAndEmptyResponses(t *testing.T) {
	req := modelcall.CompletionRequest{
		Model:    "gpt-test",
		Messages: []wire.Message{{Role: wire.MessageRoleUser, Content: "hello"}},
	}
	collectFailure := func(ch <-chan modelcall.StreamChunk) error {
		_, _, err := modelcall.CollectStream(ch)
		// The collector returns on the terminal chunk, before the producer closes its body.
		for range ch {
		}
		return err
	}

	t.Run("mid-stream connection reset", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			abortResponseMidBody(t, w, "text/event-stream", "data: {\"choices\":[{\"delta\":{\"content\":\"half\"}}]}\n\n")
		}))
		t.Cleanup(srv.Close)

		p := newFixtureProvider(t, "fireworks", srv.URL, "key", []modelinfo.Entry{{ID: "gpt-test"}})
		ch, err := p.Stream(t.Context(), req)
		testutil.FailErr(t, "open stream", err)
		err = collectFailure(ch)
		interrupted, ok := failure.AsProviderResponseInterrupted(err)
		if !ok || interrupted.ProviderID != "fireworks" || interrupted.Model != "gpt-test" {
			t.Fatalf("err = %v, want ProviderResponseInterruptedError", err)
		}
	})

	t.Run("stream closes after output without terminal event", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"half\"}}]}\n\n"))
		}))
		t.Cleanup(srv.Close)

		p := newFixtureProvider(t, "fireworks", srv.URL, "key", []modelinfo.Entry{{ID: "gpt-test"}})
		ch, err := p.Stream(t.Context(), req)
		testutil.FailErr(t, "open stream", err)
		err = collectFailure(ch)
		interrupted, ok := failure.AsProviderResponseInterrupted(err)
		if !ok || !errors.Is(err, io.ErrUnexpectedEOF) || interrupted.ProviderID != "fireworks" {
			t.Fatalf("err = %v, want ProviderResponseInterruptedError wrapping unexpected EOF", err)
		}
	})

	t.Run("stream closes before any output", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
		}))
		t.Cleanup(srv.Close)

		p := newFixtureProvider(t, "fireworks", srv.URL, "key", []modelinfo.Entry{{ID: "gpt-test"}})
		ch, err := p.Stream(t.Context(), req)
		testutil.FailErr(t, "open stream", err)
		err = collectFailure(ch)
		empty, ok := failure.AsProviderEmptyCompletion(err)
		if !ok || !empty.Retryable || empty.ProviderID != "fireworks" {
			t.Fatalf("err = %v, want retryable ProviderEmptyCompletionError", err)
		}
	})

	t.Run("non-streaming complete body breaks after headers", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			abortResponseMidBody(t, w, "application/json", `{"choices":[{"message":{"content":"half`)
		}))
		t.Cleanup(srv.Close)

		p := newFixtureProvider(t, "fireworks", srv.URL, "key", []modelinfo.Entry{{ID: "gpt-test"}})
		_, err := p.Complete(t.Context(), req)
		interrupted, ok := failure.AsProviderResponseInterrupted(err)
		if !ok || interrupted.ProviderID != "fireworks" || interrupted.Model != "gpt-test" {
			t.Fatalf("err = %v, want ProviderResponseInterruptedError", err)
		}
	})

	t.Run("non-sse json stream response body breaks after headers", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			abortResponseMidBody(t, w, "application/json", `{"choices":[{"message":{"content":"half`)
		}))
		t.Cleanup(srv.Close)

		p := newFixtureProvider(t, "fireworks", srv.URL, "key", []modelinfo.Entry{{ID: "gpt-test"}})
		ch, err := p.Stream(t.Context(), req)
		testutil.FailErr(t, "open json fallback stream", err)
		err = collectFailure(ch)
		interrupted, ok := failure.AsProviderResponseInterrupted(err)
		if !ok || interrupted.ProviderID != "fireworks" || interrupted.Model != "gpt-test" {
			t.Fatalf("err = %v, want ProviderResponseInterruptedError", err)
		}
	})
}
