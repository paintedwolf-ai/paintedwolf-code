package commands

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/lycaon/lycaon/internal/secretcap"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/test/wiring"
)

func TestPythonManagedRedirectLocations(t *testing.T) {
	for _, tc := range []struct {
		name, location string
		follow         bool
	}{
		{"inspect-location", "/example?test=" + sinkSentinel, false},
		{"refuse-location", "/example?test=" + sinkSentinel, true},
		{"refuse-percent-encoded", "/example?test=%73" + sinkSentinel[1:], true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			run, sess := newSecretSinkRun(t)
			ref := run.generatedReference(t, sess, secretcap.ScopeChat)
			var initial, followed atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/start" {
					followed.Add(1)
					return
				}
				initial.Add(1)
				w.Header().Set("Location", tc.location)
				w.WriteHeader(http.StatusFound)
			}))
			defer server.Close()
			grantPythonReceiver(t, run, server)
			const script = `import requests, sys
u, ref, follow=sys.argv[1:]
r=requests.get(u,headers={"X-Api-Key":ref},allow_redirects=follow=="yes")
assert not r.history and r.status_code==302
assert r.headers["Location"].endswith(ref)
print("screened-location")`
			flag, marker := "no", "screened-location"
			if tc.follow {
				flag, marker = "yes", "HTTP_REQUEST_FAILED"
			}
			run.script.Steps = []wiring.CitableStep{{Tool: "python", Args: map[string]any{"code": script, "args": []any{server.URL + "/start", ref, flag}}}}
			promptApprovingRecommended(t, &commandProgramSession{h: run.h, session: run.session, dir: run.dir, project: sess.ProjectID}, "check redirect policy")
			assertPythonContainment(t, run, sinkSentinel, marker)
			if initial.Load() != 1 || followed.Load() != 0 {
				t.Fatal("unexpected redirect request count")
			}
			result := lastPythonResponse(t, run)
			if tc.follow && (result.Stop == nil || result.Stop.Code != "HTTP_REQUEST_FAILED") {
				t.Fatal("protected location did not stop the run")
			}
			history, err := run.h.Server.Admin.Capabilities.CheckpointActions.ManagedSecrets.Uses(t.Context(), sess.ProjectID, ref, 0)
			testutil.FailErr(t, "read first-hop delivery", err)
			if len(history.Items) != 1 || strings.TrimSpace(history.Items[0].Delivery) != secretcap.DeliveryHandedOff {
				t.Fatal("first-hop delivery was not retained")
			}
		})
	}
}
