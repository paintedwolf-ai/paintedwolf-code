package readiness

import (
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
)

func granted(ports ...uint16) Access {
	return Access{Loopback: func(port uint16) bool { return slices.Contains(ports, port) }}
}

// A check reports what the endpoint answered, and uses only the access it has.
func TestCheckReportsWhatTheEndpointAnswered(t *testing.T) {
	for _, network := range []string{"127.0.0.1:0", "[::1]:0"} {
		listener, err := net.Listen("tcp", network)
		if err != nil {
			if strings.HasPrefix(network, "[") {
				continue // This host has no IPv6 loopback.
			}
			t.Fatalf("listen: %v", err)
		}
		var status, requests, followed atomic.Int64
		server := &httptest.Server{Listener: listener, Config: &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			requests.Add(1)
			if r.URL.Path == "/elsewhere" {
				followed.Add(1)
			}
			w.Header().Set("Location", "/elsewhere")
			w.WriteHeader(int(status.Load()))
		})}}
		server.Start()
		endpoint := netip.MustParseAddrPort(listener.Addr().String())
		host, port, url := endpoint.Addr().String(), endpoint.Port(), server.URL+"/"
		for _, code := range []int{200, 204, 302, 399, 400, 404, 503} {
			for _, method := range []string{"GET", "HEAD"} {
				status.Store(int64(code))
				if got := HTTP(t.Context(), granted(port), method, url); got != (Result{Verdict: Answered, Status: code}) {
					t.Errorf("%s %s answering %d: %+v", method, network, code, got)
				}
			}
		}
		if followed.Load() > 0 {
			t.Errorf("%s: followed a redirect", network)
		}
		served := requests.Load()
		for _, state := range []struct {
			name   string
			access Access
			tcp    Verdict
			http   Verdict
		}{
			{"granted", granted(port), Answered, Answered},
			{"another port granted", granted(port - 1), OutOfReach, OutOfReach},
		} {
			if got := TCP(t.Context(), state.access, host, port); got != (Result{Verdict: state.tcp}) {
				t.Errorf("%s, %s: connection %+v", network, state.name, got)
			}
			if got := HTTP(t.Context(), state.access, "GET", url); got.Verdict != state.http {
				t.Errorf("%s, %s: request %+v", network, state.name, got)
			}
		}
		if got := requests.Load() - served; got != 1 {
			t.Errorf("%s: %d requests reached the server, want only the granted one", network, got)
		}
		server.Close()
		if got := TCP(t.Context(), granted(port), host, port); got != (Result{Verdict: Silent}) {
			t.Errorf("closed %s: connection %+v", network, got)
		}
		if got := HTTP(t.Context(), granted(port), "GET", url); got != (Result{Verdict: Silent}) {
			t.Errorf("closed %s: request %+v", network, got)
		}
	}
	if got := TCP(t.Context(), granted(80), "192.0.2.1", 80); got.Verdict != OutOfReach {
		t.Errorf("connection outside loopback: %+v", got)
	}
	for _, url := range []string{"http://10.0.0.1/", "http://169.254.169.254/"} {
		if got := HTTP(t.Context(), granted(80), "GET", url); got.Verdict != OutOfReach {
			t.Errorf("%s: %+v", url, got)
		}
	}
	if got := TCP(t.Context(), granted(80), "name.invalid", 80); got.Verdict != Unknown {
		t.Errorf("unresolvable name: %+v", got)
	}
}
