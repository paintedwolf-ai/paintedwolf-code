package commands

import (
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync/atomic"
	"testing"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/secretcap"
	"github.com/lycaon/lycaon/internal/testutil"
	wire "github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/test/wiring"
)

func TestPythonManagedRevocationDuringRecipientReview(t *testing.T) {
	run, sess := newSecretSinkRun(t)
	ref := run.generatedReference(t, sess, secretcap.ScopeProject)
	var received atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { received.Add(1) }))
	defer server.Close()
	grantPythonReceiver(t, run, server)
	code := "import requests\nrequests.get(" + strconv.Quote(server.URL) + ",headers={'X-Api-Key':" + strconv.Quote(ref) + "})"
	run.script.Steps = []wiring.CitableStep{{Tool: "python", Args: map[string]any{"code": code}}}
	done := make(chan error, 1)
	go func() {
		_, err := run.h.Sessions.Manager.Submissions.Prompt(t.Context(), run.session, "review the recipient")
		done <- err
	}()
	kind := wire.CheckpointKindToolApproval
	revoked := false
	answered := map[string]bool{}
	session := &commandProgramSession{h: run.h, session: run.session, dir: run.dir, project: sess.ProjectID}
	svc := run.h.Server.Admin.Capabilities.CheckpointActions.ManagedSecrets
	testutil.WaitFor(t, "recipient approval followed by revocation refusal", func() bool {
		select {
		case err := <-done:
			testutil.FailErr(t, "complete request", err)
			return true
		default:
		}
		pending, err := run.h.Sessions.Checkpoints.ListPending(t.Context(), run.session, &kind)
		testutil.FailErr(t, "read cards", err)
		for _, card := range pending {
			if answered[card.ID] {
				continue
			}
			answered[card.ID] = true
			choice := card.ToolApproval.Plan.RecommendedOptionID
			for _, option := range card.ToolApproval.Plan.Options {
				if option.ID == "send_unchanged" {
					_, err := svc.RevokeByAgent(t.Context(), sess.ProjectID, run.session, ref)
					testutil.FailErr(t, "revoke during approval", err)
					revoked = true
					choice = option.ID
					break
				}
			}
			answerCard(t, session, card, choice)
		}
		return false
	})
	assertPythonContainment(t, run, sinkSentinel, "SECRET_REFERENCE_REVOKED")
	history, err := svc.Uses(t.Context(), sess.ProjectID, ref, 0)
	testutil.FailErr(t, "read withheld delivery", err)
	if !revoked || received.Load() != 0 || len(history.Items) != 1 || history.Items[0].Delivery != secretcap.DeliveryWithheld {
		t.Fatal("recipient approval did not revalidate the reference before delivery")
	}
}

func TestPythonManagedDeliveryBeforeBody(t *testing.T) {
	run, sess := newSecretSinkRun(t)
	header := run.generatedReference(t, sess, secretcap.ScopeChat)
	svc := run.h.Server.Admin.Capabilities.CheckpointActions.ManagedSecrets
	body, err := svc.Put(t.Context(), secretcap.PutRequest{ProjectID: sess.ProjectID, ChatSessionID: run.session, SessionID: run.session, OperationID: uuid.NewString(), Name: "body", Purpose: "test body delivery", Scope: secretcap.ScopeChat, Origin: secretcap.OriginGenerated, Value: "separate-body-fixture", Format: secretcap.FormatAlphanumeric, EntropyBits: 128})
	testutil.FailErr(t, "create body reference", err)
	var received atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		received.Store(r.Header.Get("X-Api-Key") == sinkSentinel && r.Header.Get("Expect") == "100-continue")
		w.Header().Set("Connection", "close")
		w.WriteHeader(http.StatusExpectationFailed)
	}))
	defer server.Close()
	grantPythonReceiver(t, run, server)
	code := `import requests, sys
u,header,body=sys.argv[1:]
r=requests.post(u,headers={"X-Api-Key":header,"Expect":"100-continue","Content-Type":"text/plain"},data=body)
assert r.status_code==417
print("headers-only")`
	run.script.Steps = []wiring.CitableStep{{Tool: "python", Args: map[string]any{"code": code, "args": []any{server.URL, header, body.Metadata.Reference}}}}
	promptApprovingRecommended(t, &commandProgramSession{h: run.h, session: run.session, dir: run.dir, project: sess.ProjectID}, "check early refusal")
	assertPythonContainment(t, run, sinkSentinel, "headers-only")
	for ref, want := range map[string]string{header: secretcap.DeliveryHandedOff, body.Metadata.Reference: secretcap.DeliveryNotDispatched} {
		uses, err := svc.Uses(t.Context(), sess.ProjectID, ref, 0)
		testutil.FailErr(t, "read delivery", err)
		if !received.Load() || len(uses.Items) != 1 || uses.Items[0].Delivery != want {
			t.Fatal("delivery history disagrees with the received request head")
		}
	}
}
