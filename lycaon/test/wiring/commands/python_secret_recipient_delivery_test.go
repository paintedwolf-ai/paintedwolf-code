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

func TestPythonManagedRecipientReview(t *testing.T) {
	for _, row := range []struct {
		name   string
		revoke bool
	}{{"granted", false}, {"revoked", true}} {
		t.Run(row.name, func(t *testing.T) { checkManagedRecipientReview(t, row.revoke) })
	}
}

func checkManagedRecipientReview(t *testing.T, revoke bool) {
	t.Helper()
	run, sess := newSecretSinkRun(t)
	ref := run.generatedReference(t, sess, secretcap.ScopeProject)
	var received atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { received.Add(1) }))
	defer server.Close()
	grantPythonReceiver(t, run, server)
	code := "import requests\nrequests.get(" + strconv.Quote(server.URL) + ",headers={'X-Api-Key':" + strconv.Quote(ref) + "})\nprint('recipient-approved')"
	run.script.Steps = []wiring.CitableStep{{Tool: "python", Args: map[string]any{"code": code}}}
	done := make(chan error, 1)
	go func() {
		_, err := run.h.Sessions.Manager.Submissions.Prompt(t.Context(), run.session, "review the recipient")
		done <- err
	}()
	kind := wire.CheckpointKindToolApproval
	reviewed := false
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
					if revoke {
						_, err := svc.RevokeByAgent(t.Context(), sess.ProjectID, run.session, ref)
						testutil.FailErr(t, "revoke during approval", err)
					}
					reviewed = true
					choice = option.ID
					break
				}
			}
			answerCard(t, session, card, choice)
		}
		return false
	})
	marker := "recipient-approved"
	if revoke {
		marker = "SECRET_REFERENCE_REVOKED"
	}
	assertPythonContainment(t, run, sinkSentinel, marker)
	history, err := svc.Uses(t.Context(), sess.ProjectID, ref, 0)
	testutil.FailErr(t, "read withheld delivery", err)
	if !reviewed || len(history.Items) != 1 {
		t.Fatal("expected one reviewed recipient")
	}
	item := history.Items[0]
	if !revoke {
		if item.Outcome != secretcap.UseResolved || item.Delivery != secretcap.DeliveryHandedOff || received.Load() != 1 || len(item.Recipients) != 1 || item.Recipients[0].Label != server.URL {
			t.Fatalf("approved delivery has %d recipient labels and %d requests", len(item.Recipients), received.Load())
		}
		return
	}
	if received.Load() != 0 || item.Delivery != secretcap.DeliveryWithheld {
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

func TestPythonManagedErrorAfterDelivery(t *testing.T) {
	run, sess := newSecretSinkRun(t)
	ref := run.generatedReference(t, sess, secretcap.ScopeChat)
	var received atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		received.Store(r.Header.Get("X-Api-Key") == sinkSentinel)
		conn, _, err := w.(http.Hijacker).Hijack()
		if err != nil {
			t.Error("fixture could not terminate the response")
			return
		}
		_ = conn.Close()
	}))
	defer server.Close()
	grantPythonReceiver(t, run, server)
	const script = `import requests,sys
url,ref=sys.argv[1:]
try:
    requests.get(url+"/ended?fixture=query-ignored",headers={"X-Api-Key":ref})
except requests.RequestException as error:
    assert url in str(error) and "/ended" in str(error)
    assert "query-ignored" not in str(error)
    print(str(error), "closed-response")
else:
    raise AssertionError("incomplete HTTP response was accepted")`
	run.script.Steps = []wiring.CitableStep{{Tool: "python", Args: map[string]any{"code": script, "args": []any{server.URL, ref}}}}
	promptApprovingRecommended(t, &commandProgramSession{h: run.h, session: run.session, dir: run.dir, project: sess.ProjectID}, "check response error")
	assertPythonContainment(t, run, sinkSentinel, "closed-response")
	history, err := run.h.Server.Admin.Capabilities.CheckpointActions.ManagedSecrets.Uses(t.Context(), sess.ProjectID, ref, 0)
	testutil.FailErr(t, "read history after response error", err)
	if !received.Load() || len(history.Items) != 1 || history.Items[0].Delivery != secretcap.DeliveryHandedOff {
		t.Fatal("response failure discarded a completed delivery")
	}
}
