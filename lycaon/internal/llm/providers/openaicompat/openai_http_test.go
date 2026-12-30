package openaicompat

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/httpclient"
	"github.com/lycaon/lycaon/internal/llm/providerhttp"
	"github.com/lycaon/lycaon/internal/llm/providerprofile"
)

// The transport bounds the response-header wait.
func TestStreamingHTTPClientResponseHeaderTimeout(t *testing.T) {
	mockServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Hold the connection past the header deadline.
		<-r.Context().Done()
	}))
	defer mockServer.Close()

	client := providerhttp.NewStreamingClient(50 * time.Millisecond)
	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, mockServer.URL, nil)
	if err != nil {
		t.Fatalf("new request: %v", err)
	}

	resp, err := client.Do(req)
	if err == nil {
		_ = resp.Body.Close()
		t.Fatal("expected header-timeout error, got response")
	}
}

// The header timeout does not limit the response body.
func TestStreamingHTTPClientAllowsLongStreamBody(t *testing.T) {
	mockServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		if flusher, ok := w.(http.Flusher); ok {
			flusher.Flush()
		}
		time.Sleep(80 * time.Millisecond)
		fmt.Fprint(w, "data: delayed-chunk\n\n")
		if flusher, ok := w.(http.Flusher); ok {
			flusher.Flush()
		}
		fmt.Fprintln(w, "data: [DONE]")
		if flusher, ok := w.(http.Flusher); ok {
			flusher.Flush()
		}
	}))
	defer mockServer.Close()

	client := providerhttp.NewStreamingClient(50 * time.Millisecond)
	defer client.CloseIdleConnections()
	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, mockServer.URL, nil)
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("do: %v", err)
	}
	raw, readErr := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if readErr != nil {
		t.Fatalf("read delayed stream body: %v", readErr)
	}
	if !strings.Contains(string(raw), "data: delayed-chunk") || !strings.Contains(string(raw), "data: [DONE]") {
		t.Fatalf("delayed stream body = %q, want delayed-chunk and [DONE]", string(raw))
	}
}

// Non-streaming generation needs a longer header wait.
func TestCompleteHTTPClientUsesLongerHeaderTimeout(t *testing.T) {
	if httpclient.DefaultResponseHeader != time.Minute {
		t.Fatalf("remote stream ResponseHeaderTimeout = %v, want 1m", httpclient.DefaultResponseHeader)
	}
	p := newFixtureProvider(t, "openai", "https://api.openai.com/v1", "k", nil)
	streamTO := responseHeaderTimeoutOf(p.streamClient)
	completeTO := responseHeaderTimeoutOf(p.completeClient)
	if streamTO != httpclient.DefaultResponseHeader {
		t.Fatalf("stream ResponseHeaderTimeout = %v, want %v", streamTO, httpclient.DefaultResponseHeader)
	}
	if completeTO != providerprofile.HostedCompleteResponseHeaderTimeout {
		t.Fatalf("complete ResponseHeaderTimeout = %v, want %v", completeTO, providerprofile.HostedCompleteResponseHeaderTimeout)
	}
	if completeTO <= streamTO {
		t.Fatalf("complete timeout %v must exceed stream TTFT %v", completeTO, streamTO)
	}
}

func TestLocalOpenAICompatibleCompleteOutlivesBackgroundBudget(t *testing.T) {
	p := newFixtureProvider(t, "local", "http://localhost:1234/v1", "", nil).
		WithProfile(providerprofile.Lmstudio())
	got := responseHeaderTimeoutOf(p.completeClient)
	if got != providerprofile.LocalInferenceCompleteResponseHeaderTimeout {
		t.Fatalf("complete ResponseHeaderTimeout = %v want %v", got, providerprofile.LocalInferenceCompleteResponseHeaderTimeout)
	}
	if got <= p.Profile().BackgroundUtilityCallTimeout {
		t.Fatalf("transport timeout %v must outlive background context %v", got, p.Profile().BackgroundUtilityCallTimeout)
	}
}

func responseHeaderTimeoutOf(client *http.Client) time.Duration {
	if client == nil || client.Transport == nil {
		return 0
	}
	tr, ok := client.Transport.(*providerhttp.Transport)
	if !ok {
		return 0
	}
	return tr.DefaultHeaderTimeout()
}
