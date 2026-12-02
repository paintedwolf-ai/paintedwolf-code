package commands

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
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
		follow, other  bool
	}{
		{"inspect-location", "/example?test=" + sinkSentinel, false, true},
		{"refuse-location", "/example?test=" + sinkSentinel, true, false},
		{"refuse-percent-encoded", "/example?test=%73" + sinkSentinel[1:], true, true},
		{"refuse-protected-path", "/landed/" + sinkSentinel, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			runManagedRedirectCase(t, tc.location, tc.follow, tc.other)
		})
	}
}

func runManagedRedirectCase(t *testing.T, location string, follow, crossOrigin bool) (string, string, string) {
	t.Helper()
	return runManagedRedirectFixture(t, location, sinkSentinel, "", follow, crossOrigin)
}

// A port of zero guarantees the protected second hop cannot deliver any bytes,
// independently of the rule under test.
func TestPythonManagedMalformedLocation(t *testing.T) {
	for i, tc := range []struct{ value, query, path string }{
		{"sample", "?k=s%61mple&bad=%zz", "/landed"},
		{"sample", "?bad=%zz&k=s%61mple", "/landed"},
		{"per%cent", "?k=per%25c%65nt", "/bad%zz"},
		{"p@ss:w\"or\\d&é", "?bad=%zz&k=" + url.QueryEscape("p@ss:w\"or\\d&é"), "/landed"},
	} {
		t.Run([]string{"after", "before", "path", "punctuation"}[i], func(t *testing.T) {
			runManagedRedirectFixture(t, tc.path+tc.query, tc.value, "http://127.0.0.1:0", true, true)
		})
	}
}

func runManagedRedirectFixture(t *testing.T, location, value, closedOrigin string, follow, crossOrigin bool) (string, string, string) {
	t.Helper()
	run, sess := newSecretSinkRun(t)
	put, err := run.h.Server.Admin.Capabilities.CheckpointActions.ManagedSecrets.Put(t.Context(), secretcap.PutRequest{ProjectID: sess.ProjectID, ChatSessionID: run.session, SessionID: run.session, OperationID: "redirect", Name: "redirect fixture", Scope: secretcap.ScopeChat, Origin: secretcap.OriginGenerated, Value: value, Format: secretcap.FormatBase64URL, EntropyBits: 128})
	testutil.FailErr(t, "create redirect fixture", err)
	ref := put.Metadata.Reference
	var initial, followed atomic.Int32
	var listeners []*httptest.Server
	if closedOrigin != "" {
		location = closedOrigin + location
	} else if crossOrigin {
		second := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { followed.Add(1) }))
		defer second.Close()
		listeners = append(listeners, second)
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
	grantPythonReceiver(t, run, append(listeners, server)...)
	const script = `import requests, sys
u, ref, follow=sys.argv[1:]
r=requests.get(u,headers={"X-Api-Key":ref},allow_redirects=follow=="yes")
assert not r.history and r.status_code==302
assert r.headers["Location"].endswith(ref)
print("screened-location")`
	flag, marker := "no", "screened-location"
	if follow {
		flag, marker = "yes", "HTTP_REQUEST_FAILED"
	}
	run.script.Steps = []wiring.CitableStep{{Tool: "python", Args: map[string]any{"code": script, "args": []any{server.URL + "/start", ref, flag}}}}
	promptApprovingRecommended(t, &commandProgramSession{h: run.h, session: run.session, dir: run.dir, project: sess.ProjectID}, "check redirect policy")
	assertPythonContainment(t, run, value, marker)
	if initial.Load() != 1 || followed.Load() != 0 {
		t.Fatal("unexpected redirect request count")
	}
	result := lastPythonResponse(t, run)
	if follow && (result.Stop == nil || result.Stop.Code != "HTTP_REQUEST_FAILED") {
		t.Fatal("protected location did not stop the run")
	}
	wantURL := ""
	if follow {
		wantURL = location
		if !crossOrigin {
			wantURL = server.URL + location
		}
		wantURL, _, _ = strings.Cut(wantURL, "?")
		wantURL = strings.ReplaceAll(wantURL, value, ref)
		wantURL = strings.ReplaceAll(wantURL, "%zz", "%25zz")
		if result.Stop.Reason != "HTTP_REQUEST_FAILED "+wantURL || !slices.Equal(result.Stop.RedirectSecretReferences, []string{ref}) || len(result.Stop.Redirects) != 1 {
			t.Fatal("missing protected redirect facts")
		}
		hop, ok := result.Stop.Redirects[0].(map[string]any)
		if !ok || hop["url"] != server.URL+"/start" || hop["location"] != wantURL {
			t.Fatal("stop hop URLs differ from the reviewed origin and path")
		}

	}
	history, err := run.h.Server.Admin.Capabilities.CheckpointActions.ManagedSecrets.Uses(t.Context(), sess.ProjectID, ref, 0)
	testutil.FailErr(t, "read first-hop delivery", err)
	if len(history.Items) != 1 || strings.TrimSpace(history.Items[0].Delivery) != secretcap.DeliveryHandedOff {
		t.Fatal("first-hop delivery was not retained")
	}
	return server.URL + "/start", wantURL, ref
}
