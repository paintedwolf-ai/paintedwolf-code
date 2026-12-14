package commands

import (
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/secretcap"
	"github.com/lycaon/lycaon/internal/secretmatch"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/test/wiring"
)

func TestPythonRefusalsUseNativeSecretHistory(t *testing.T) {
	for _, which := range []string{"missing", "revoked", "expired", "sibling-chat", "other-project"} {
		t.Run(which, func(t *testing.T) {
			run, sess := newSecretSinkRun(t)
			svc := run.h.Server.Admin.Capabilities.CheckpointActions.ManagedSecrets
			ref := secretmatch.ReferenceToken(uuid.NewString())
			project, chat := sess.ProjectID, run.session
			wantStop := "SECRET_REFERENCE_NOT_FOUND"
			wantUse := ""
			if which != "missing" {
				if which == "other-project" {
					project = uuid.NewString()
					testdbseed.InsertProject(t, run.h.DB, project)
				}
				if which == "sibling-chat" || which == "other-project" {
					chat = uuid.NewString()
					testdbseed.InsertSession(t, run.h.DB, chat, project)
				}
				req := secretcap.PutRequest{ProjectID: project, SessionID: chat, ChatSessionID: chat, OperationID: "scope-fixture", Scope: secretcap.ScopeChat, Name: "Scoped password", Purpose: "scope test", Origin: secretcap.OriginGenerated, Value: sinkSentinel, Format: secretcap.FormatAlphanumeric, EntropyBits: 128}
				if which == "expired" {
					req.AgentUseTTL = time.Millisecond
				}
				put, err := svc.Put(t.Context(), req)
				testutil.FailErr(t, "create scoped fixture", err)
				ref = put.Metadata.Reference
				switch which {
				case "revoked":
					_, err = svc.RevokeByAgent(t.Context(), project, chat, ref)
					testutil.FailErr(t, "revoke fixture", err)
					wantStop, wantUse = "SECRET_REFERENCE_REVOKED", secretcap.UseRevoked
				case "expired":
					wantStop, wantUse = "SECRET_REFERENCE_AGENT_USE_EXPIRED", secretcap.UseAgentUseExpired
				case "sibling-chat":
					wantStop, wantUse = "SECRET_REFERENCE_OUT_OF_SCOPE", secretcap.UseOutOfScope
				case "other-project":
					wantStop = "SECRET_REFERENCE_OUT_OF_SCOPE"
				}
			}
			var received atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { received.Add(1) }))
			defer server.Close()
			grantPythonReceiver(t, run, server)
			code := "import requests\nrequests.get(" + strconv.Quote(server.URL) + ",headers={'X-Api-Key':" + strconv.Quote(ref) + "})"
			run.script.Steps = []wiring.CitableStep{pythonFile(t, run, code)}
			promptApprovingRecommended(t, &commandProgramSession{h: run.h, session: run.session, dir: run.dir, project: sess.ProjectID}, "check refused request")
			assertPythonContainment(t, run, sinkSentinel, wantStop)
			if received.Load() != 0 {
				t.Fatal("refusal dispatched a request")
			}
			if which == "missing" {
				var count int
				id, _ := secretmatch.ParseReferenceToken(ref)
				err := run.h.DB.QueryRowContext(t.Context(), "SELECT count(*) FROM managed_secret_uses WHERE secret_id = ?", id).Scan(&count)
				testutil.FailErr(t, "verify missing history", err)
				if count != 0 {
					t.Fatal("missing reference acquired a history row")
				}
			} else {
				history, err := svc.Uses(t.Context(), project, ref, 0)
				testutil.FailErr(t, "read refusal history", err)
				if wantUse == "" && len(history.Items) != 0 || wantUse != "" && (len(history.Items) != 1 || history.Items[0].Outcome != wantUse) {
					t.Error("history disagrees with native refusal")
				}
			}
		})
	}
}

func TestPythonRefusesReferencesOutsideRequestSlots(t *testing.T) {
	for _, tc := range []struct{ position, call string }{
		{"url", `requests.get(url,params={"token":ref})`},
		{"url", `requests.get(url+"/"+ref)`},
		{"url", `requests.get(url,headers={"Host":ref})`},
		{"header", `requests.get(url,headers={"Authorization":"Basic "+ref})`},
		{"header", `requests.get(url,headers={"Authorization":"Basic "+__import__("base64").b64encode(ref.encode()).decode()})`},
		{"body", `requests.post(url,headers={"Content-Type":"application/json"},data='{"text":"\\ud800","ref":"'+ref+'"}')`},
		{"header_name", `requests.get(url,headers={ref:"value"})`},
		{"json_key", `requests.post(url,json={"nested":{ref:"value"}})`},
		{"form_name", `requests.post(url,data={ref:"value"})`},
		{"body", `requests.post(url,files={"attachment":("example.txt",ref)})`},
		{"body", `requests.post(url,data=ref.encode())`},
		{"body", `requests.post(url,headers={"Content-Type":"application/json"},data='{"x":"'+ref+'"')`},
		{"body", `requests.post(url,headers={"Content-Type":"application/json"},data='{"x":"'+ref+'","x":1}')`},
	} {
		t.Run(tc.position, func(t *testing.T) {
			run, sess := newSecretSinkRun(t)
			var count atomic.Int32
			receiver := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { count.Add(1) }))
			defer receiver.Close()
			grantPythonReceiver(t, run, receiver)
			ref := run.generatedReference(t, sess, secretcap.ScopeChat)
			run.script.Steps = []wiring.CitableStep{pythonFile(t, run, strings.Join([]string{"import requests", "url=" + strconv.Quote(receiver.URL), "ref=" + strconv.Quote(ref), tc.call}, "\n"))}
			promptApprovingRecommended(t, &commandProgramSession{h: run.h, session: run.session, dir: run.dir, project: sess.ProjectID}, "check request slots")
			assertPythonContainment(t, run, sinkSentinel, "SECRET_REFERENCE_OUTSIDE_SINK")
			if count.Load() != 0 {
				t.Error("invalid request reached receiver")
			}
			_, r := lastPythonStage(t, run)
			if r.Stop == nil || r.Stop.SecretRequestPosition != tc.position {
				t.Error("stop does not carry the request position")
			}
		})
	}
}

// Bundling the interpreter does not make program arguments a secret sink.
func TestPythonCommandRejectsReferencesBeforeGuestLaunch(t *testing.T) {
	run, ref := pythonRecordSession(t)
	source := "import requests; requests.get('https://fixture.invalid', headers={'X-Key':" + strconv.Quote(ref) + "})"
	steps := []wiring.CitableStep{pythonCall(source), pythonCall("import sys; print(sys.argv[1])", ref)}
	for i, result := range runRecordSteps(t, run, steps...) {
		out := run.h.SettledCommandOutcome(t, run.session, result.Content)
		if out.Refusal == nil || out.Refusal.Code != "SECRET_REFERENCE_OUTSIDE_SINK" || len(out.PythonRuntimes) != 0 || out.CompletedEffects != 0 || out.UncertainEffects != 0 {
			t.Errorf("input %d: stop=%s guest stages=%d effects=%d uncertain=%d", i, out.StopCode, len(out.PythonRuntimes), out.CompletedEffects, out.UncertainEffects)
		}
	}
}
