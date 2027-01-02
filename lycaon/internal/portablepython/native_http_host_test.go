package portablepython_test

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/portablepython"
	"github.com/lycaon/lycaon/internal/pythonadmission"
	"github.com/lycaon/lycaon/internal/pythonruntime"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/pyhttpfixture"
)

// Exercise the same-origin and cross-origin Host behavior pinned by native curl.
func TestNativeGuestReviewedHostOverride(t *testing.T) {
	svc := newRealPortablePythonService(t)
	for _, allow := range []bool{false, true} {
		name := "target denied"
		if allow {
			name = "target allowed"
		}
		t.Run(name, func(t *testing.T) {
			var first, second atomic.Int32
			to := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				second.Add(1)
				if r.Host == "vhost.example.com" {
					t.Error("Host override followed across origins")
				}
				io.WriteString(w, "arrived")
			}))
			defer to.Close()
			from := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				first.Add(1)
				if r.Host != "vhost.example.com" {
					t.Error("missing approved Host override")
				}
				target := to.URL
				if r.URL.Path == "/start" {
					target = "/next"
				}
				http.Redirect(w, r, target, http.StatusFound)
			}))
			defer from.Close()
			routes := []*httptest.Server{from}
			if allow {
				routes = append(routes, to)
			}
			authority := pyhttpfixture.Authority(t, routes...)
			if !allow {
				authority.Tool.Local.LoopbackConnectPorts = append(authority.Tool.Local.LoopbackConnectPorts, uint16(to.Listener.Addr().(*net.TCPAddr).Port))
			}
			resp, err := svc.ExecuteTool(t.Context(), portablepython.ToolRequest{Mode: pythonruntime.ModeCode,
				Code: "import requests,sys; print(requests.get(sys.argv[1],headers={'Host':'vhost.example.com'}).text)", Args: []string{from.URL + "/start"},
				Caller: portablepython.Caller{
					CallID:    "host-override",
					SessionID: "host-override",
					Actor:     "implement",
					View:      "workspace",
				}, HTTP: authority,
				Policy: func(context.Context, pythonruntime.ReachedOperation) pythonadmission.PolicyDecision {
					return pythonadmission.PolicyDecision{Kind: pythonruntime.DecisionAllow}
				},
			})
			testutil.FailErr(t, "execute reviewed Host override", err)
			if first.Load() != 2 {
				t.Fatalf("first origin received %d requests", first.Load())
			}
			if allow {
				if second.Load() != 1 || !resp.CleanCompletion || strings.TrimSpace(resp.Stdout) != "arrived" {
					t.Fatalf("allowed route: hits=%d stop=%v", second.Load(), resp.Stop)
				}
			} else if second.Load() != 0 || resp.Stop == nil || resp.Stop.Code != policycode.HttpRequestHostDenied {
				t.Fatalf("denied route: hits=%d stop=%v", second.Load(), resp.Stop)
			} else {
				records := resp.AdmissionEvidence.HTTPRecords()
				if len(records) != 1 || len(records[0].Redirects) != 2 || !records[0].Redirects[0].Admitted || records[0].Redirects[1].Admitted || records[0].Redirects[1].StopCode != resp.Stop.Code {
					t.Fatal("admission chain lost the distinction between delivered and refused hops")
				}
			}
		})
	}
}
