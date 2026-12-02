package commands

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/lycaon/lycaon/internal/pythonevidence"
	"github.com/lycaon/lycaon/internal/secretcap"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/test/wiring"
)

func TestPythonManagedRedirectLocations(t *testing.T) {
	for _, tc := range []struct {
		name, location string
		follow, other  bool
	}{
		{"inspect-location", "/example?test=" + sinkSentinel, false, true},
		{"refuse-location", "/example?test=" + sinkSentinel, true, false},
		{"refuse-percent-encoded", "/example?test=%73" + sinkSentinel[1:], true, true},
		{"refuse-protected-path", "/landed/" + sinkSentinel, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			run, sess := newSecretSinkRun(t)
			ref := run.generatedReference(t, sess, secretcap.ScopeChat)
			var initial, followed atomic.Int32
			location := tc.location
			if tc.other {
				second := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { followed.Add(1) }))
				defer second.Close()
				grantPythonReceiver(t, run, second)
				location = second.URL + location
			}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/start" {
					followed.Add(1)
					return
				}
				initial.Add(1)
				w.Header().Set("Location", location)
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
			if tc.follow {
				wantURL := location
				if !tc.other {
					wantURL = server.URL + location
				}
				wantURL, _, _ = strings.Cut(wantURL, "?")
				wantURL = strings.ReplaceAll(wantURL, sinkSentinel, ref)
				if !slices.Equal(result.Stop.RedirectSecretReferences, []string{ref}) || len(result.Stop.Redirects) != 1 {
					t.Fatal("missing protected redirect facts")
				}
				hop, ok := result.Stop.Redirects[0].(map[string]any)
				if !ok || hop["url"] != server.URL+"/start" || hop["location"] != wantURL {
					t.Fatal("stop hop URLs differ from the reviewed origin and path")
				}
				assertProtectedHopEvidence(t, server.URL+"/start", wantURL, ref)
			}
			history, err := run.h.Server.Admin.Capabilities.CheckpointActions.ManagedSecrets.Uses(t.Context(), sess.ProjectID, ref, 0)
			testutil.FailErr(t, "read first-hop delivery", err)
			if len(history.Items) != 1 || strings.TrimSpace(history.Items[0].Delivery) != secretcap.DeliveryHandedOff {
				t.Fatal("first-hop delivery was not retained")
			}
		})
	}
}

func assertProtectedHopEvidence(t *testing.T, from, to, ref string) {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(os.Getenv("LYCAON_CONFIG_DIR"), "portable-python", "receipts", "http.jsonl"))
	testutil.FailErr(t, "read HTTP evidence", err)
	for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		var event pythonevidence.LedgerHTTP
		testutil.FailErr(t, "decode HTTP evidence", json.Unmarshal([]byte(line), &event))
		if event.Record.URL != from || len(event.Record.Redirects) != 1 {
			continue
		}
		hop := event.Record.Redirects[0]
		if hop.FromURL == from && hop.ToURL == to && !hop.Admitted && slices.Equal(hop.RedirectSecretReferences, []string{ref}) {
			return
		}
	}
	t.Fatal("missing value-free refused hop in the admission evidence")
}
