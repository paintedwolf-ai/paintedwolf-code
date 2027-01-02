package portablepython_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync/atomic"
	"testing"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/portablepython"
	"github.com/lycaon/lycaon/internal/pythonadmission"
	"github.com/lycaon/lycaon/internal/pythonruntime"
	"github.com/lycaon/lycaon/internal/secretcap"
	"github.com/lycaon/lycaon/internal/secretmatch"
	"github.com/lycaon/lycaon/internal/testsecret"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/pyhttpfixture"
)

func TestManagedRedirectRetainsValueFreeAdmissionHop(t *testing.T) {
	svc := newRealPortablePythonService(t)
	const value = "fixture-redirect-value"
	f := testsecret.New(t, "project", "session", "session")
	ref := f.Put(t, "fixture", value, secretcap.ScopeChat, secretcap.OriginGenerated).Reference
	var initial, followed atomic.Int32
	b := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { followed.Add(1) }))
	defer b.Close()
	a := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		initial.Add(1)
		w.Header().Set("Location", b.URL+"/landed/"+value+"?ignore=parameter")
		w.WriteHeader(http.StatusFound)
	}))
	defer a.Close()
	authority := pyhttpfixture.Authority(t, a, b)
	authority.Tool.Identity.ProjectID, authority.Tool.Identity.SessionID = "project", "session"
	authority.Tool.Identity.ToolCallID = "managed-redirect"
	matcher, err := secretmatch.BuildMatcher()
	testutil.FailErr(t, "build matcher", err)
	matcher.SetFingerprinter(f.Fingerprinter)
	authority.Deps.SecretMatcher = matcher
	authority.Deps.SecretAsk = func(context.Context, secretmatch.Alert) (secretmatch.Resolution, error) {
		return secretmatch.Resolution{Decision: secretmatch.SendUnchanged}, nil
	}
	authority.Deps.ResolveSecrets = f.Service.Resolve
	resp, err := svc.ExecuteTool(t.Context(), portablepython.ToolRequest{
		Mode: pythonruntime.ModeCode, Code: "import requests,sys\nrequests.get(sys.argv[1],headers={'X-Fixture':sys.argv[2]})", Args: []string{a.URL + "/start", ref},
		Caller: portablepython.Caller{
			CallID:    "managed-redirect",
			SessionID: "session",
			View:      "workspace",
			Actor:     "implement",
		}, HTTP: authority,
		Policy: func(context.Context, pythonruntime.ReachedOperation) pythonadmission.PolicyDecision {
			return pythonadmission.PolicyDecision{Kind: pythonruntime.DecisionAllow}
		},
	})
	testutil.FailErr(t, "execute managed request", err)
	records := resp.AdmissionEvidence.HTTPRecords()
	if initial.Load() != 1 || followed.Load() != 0 || resp.Stop == nil || len(records) != 1 || len(records[0].Redirects) != 1 {
		t.Fatal("expected a first-hop response and one refused redirect")
	}
	hop := records[0].Redirects[0]
	if hop.Admitted || hop.StopCode != policycode.HttpRequestFailed || !slices.Equal(hop.RedirectSecretReferences, []string{ref}) || hop.FromURL != a.URL+"/start" || hop.ToURL != b.URL+"/landed/"+ref {
		t.Fatal("unexpected value-free admission evidence")
	}
}
