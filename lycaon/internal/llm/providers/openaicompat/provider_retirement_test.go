package openaicompat

import (
	"context"
	"crypto/x509"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/llm/providerhttp"
)

func TestProviderRetiresActiveHTTP2Connection(t *testing.T) {
	type exchange struct {
		peer   string
		finish chan struct{}
	}
	started := make(chan exchange, 2)
	closed := make(chan struct{}, 2)
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.ProtoMajor != 2 {
			t.Errorf("negotiated %s", r.Proto)
		}
		stream := exchange{r.RemoteAddr, make(chan struct{})}
		started <- stream
		select {
		case <-stream.finish:
			fmt.Fprint(w, `{"choices":[{"message":{"content":"intact"},"finish_reason":"stop"}]}`)
		case <-r.Context().Done():
		}
	}))
	server.EnableHTTP2 = true
	server.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		if state == http.StateClosed {
			closed <- struct{}{}
		}
	}
	server.StartTLS()
	defer server.Close()

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	p := New("fixture", server.URL, "", nil)
	tr := p.completeClient.Transport.(*providerhttp.Transport)
	tr.TLSClientConfig.RootCAs = x509.NewCertPool()
	tr.TLSClientConfig.RootCAs.AddCert(server.Certificate())
	done := make(chan error, 2)
	start := func() exchange {
		go func() {
			reply, err := p.Complete(ctx, modelcall.CompletionRequest{Model: "model"})
			if err == nil && reply.Content != "intact" {
				err = fmt.Errorf("reply content = %q", reply.Content)
			}
			done <- err
		}()
		select {
		case stream := <-started:
			return stream
		case err := <-done:
			t.Fatalf("inference completed before server received it: %v", err)
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
		return exchange{}
	}

	first := start()
	second := start()
	if first.peer != second.peer {
		t.Fatalf("streams used different peers %s and %s", first.peer, second.peer)
	}
	p.CloseIdleConnections()
	for _, stream := range []exchange{first, second} {
		close(stream.finish)
		select {
		case err := <-done:
			if err != nil {
				t.Fatalf("provider request failed while closing idle connections: %v", err)
			}
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
	select {
	case <-closed:
	case <-ctx.Done():
		t.Fatal("retired multiplexed connection survived both responses")
	}
}
