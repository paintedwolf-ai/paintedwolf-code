package httpaction

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/outboundhttp"
	"github.com/lycaon/lycaon/internal/tools"
)

// The reader of a streamed response may keep each byte it gets, so its origin
// is known before the first one, and also when the transfer breaks off.
func TestAStreamsOriginIsKnownBeforeItsBytes(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Length", "100")
		_, _ = io.WriteString(w, "part of it")
	}))
	defer server.Close()
	endpoint := netip.MustParseAddrPort(server.Listener.Addr().String())
	tc := tools.ToolContext{
		Identity: tools.InvocationIdentity{SessionID: t.Name(), ToolCallID: "stream"},
		Local:    tools.InvocationLocal{LoopbackConnectGranted: true, LoopbackConnectPorts: []uint16{endpoint.Port()}},
	}
	const address = "http://data.example.com/table"
	var origin []string
	ctx := evidence.WithExchangeProvenanceObserver(t.Context(), func(exchange evidence.ExchangeProvenance) {
		if exchange.External && exchange.AnyOutput {
			origin = exchange.ObservedURLs
		}
	})
	received := 0
	_, err := Perform(ctx, Deps{Boundary: testBoundary()}, map[string]any{"url": address}, tc, ExchangeOptions{
		Dial: []outboundhttp.ResolveMapping{{Host: "data.example.com", Port: 80, TargetHost: "127.0.0.1", TargetPort: endpoint.Port()}},
		StreamBody: func(_ outboundhttp.ResponseHead, body io.Reader) error {
			if !slices.Equal(origin, []string{address}) {
				t.Errorf("origin before the body = %v, want %s", origin, address)
			}
			data, err := io.ReadAll(body)
			received = len(data)
			return err
		},
	})
	if received == 0 || !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("the transfer did not break off after some bytes: %d bytes, %v", received, err)
	}
}
