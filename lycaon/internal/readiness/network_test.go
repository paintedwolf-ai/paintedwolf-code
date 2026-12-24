package readiness

import (
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

// checkOnce probes a target once with every loopback port granted.
func checkOnce(t *testing.T, raw, method string) Result {
	t.Helper()
	probe := OpenNetwork(Subscription{Target: target(t, raw, method), Authority: Authority{Loopback: EveryPort()}})
	defer probe.Close()
	if !probe.Admit(t.Context()) {
		return Result{Verdict: Denied}
	}
	return probe.Check(t.Context())
}

func TestNetworkProbeReportsWhatTheEndpointAnswered(t *testing.T) {
	for _, network := range []string{"127.0.0.1:0", "[::1]:0"} {
		listener, err := net.Listen("tcp", network)
		if err != nil {
			if strings.HasPrefix(network, "[") {
				continue // This host has no IPv6 loopback.
			}
			t.Fatalf("listen: %v", err)
		}
		var status, followed atomic.Int64
		server := &httptest.Server{Listener: listener, Config: &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/elsewhere" {
				followed.Add(1)
			}
			w.Header().Set("Location", "/elsewhere")
			w.WriteHeader(int(status.Load()))
		})}}
		server.Start()
		for _, code := range []int{200, 204, 302, 399, 400, 404, 503} {
			for _, method := range []string{"GET", "HEAD"} {
				status.Store(int64(code))
				want := Result{Verdict: Observed, Ready: code <= 399, Status: code}
				if got := checkOnce(t, server.URL+"/", method); got != want {
					t.Errorf("%s %s answering %d: %+v, want %+v", method, network, code, got, want)
				}
			}
		}
		if followed.Load() > 0 {
			t.Errorf("%s: followed a redirect", network)
		}
		address := listener.Addr().String()
		if got := checkOnce(t, address, ""); got != (Result{Verdict: Observed, Ready: true}) {
			t.Errorf("listening %s: %+v", address, got)
		}
		server.Close()
		for _, raw := range []string{address, "http://" + address + "/"} {
			if got := checkOnce(t, raw, ""); got != (Result{Verdict: Observed}) {
				t.Errorf("refused %s: %+v", raw, got)
			}
		}
	}
	for _, raw := range []string{"192.0.2.1:80", "http://10.0.0.1/", "http://169.254.169.254/"} {
		if got := checkOnce(t, raw, ""); got.Verdict != Denied {
			t.Errorf("%s: %+v, want denied", raw, got)
		}
	}
	if got := checkOnce(t, "name.invalid:80", ""); got.Verdict != Unknown {
		t.Errorf("unresolvable name: %+v, want unknown", got)
	}
}
