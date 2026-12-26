package commands

import (
	"bytes"
	"encoding/json"
	"github.com/lycaon/lycaon/internal/pythonevidence"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/secretcap"
	"github.com/lycaon/lycaon/internal/testutil"
	wire "github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/test/wiring"
)

func TestPythonManagedRecipientReview(t *testing.T) {
	for _, frontend := range []string{"python", "curl"} {
		for _, mode := range []string{"granted", "silent"} {
			t.Run(frontend+"/"+mode, func(t *testing.T) { checkManagedRecipientReview(t, frontend, mode) })
		}
	}
	t.Run("revoked", func(t *testing.T) { checkManagedRecipientReview(t, "python", "revoked") })
}

func checkManagedRecipientReview(t *testing.T, frontend, mode string) {
	t.Helper()
	run, sess := newSecretSinkRun(t)
	if frontend == "python" {
		requirePythonHTTPRuntime(t, run)
	}
	scope := secretcap.ScopeProject
	if mode == "silent" {
		scope = secretcap.ScopeChat
	}
	ref := run.generatedReference(t, sess, scope)
	var received atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Api-Key") == sinkSentinel {
			received.Add(1)
		}
		_, _ = io.WriteString(w, "recipient-approved")
	}))
	defer server.Close()
	grantPythonReceiver(t, run, server)
	code := "import requests\nrequests.get(" + strconv.Quote(server.URL+"/resource") + ",headers={'X-Api-Key':" + strconv.Quote(ref) + "})\nprint('recipient-approved')"
	run.script.Steps = []wiring.CitableStep{{Tool: "python", Args: map[string]any{"code": code}}}
	if frontend == "curl" {
		run.script.Steps = []wiring.CitableStep{{Command: "curl -s -H 'X-Api-Key: " + ref + "' " + server.URL + "/resource"}}
	}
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
					if mode == "revoked" {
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
	if mode == "revoked" {
		marker = "SECRET_REFERENCE_REVOKED"
	}
	if frontend == "python" {
		assertPythonContainment(t, run, sinkSentinel, marker)
	} else {
		messages, err := run.h.Store.Transcript.GetMessages(t.Context(), run.session)
		testutil.FailErr(t, "read command transcript", err)
		var text bytes.Buffer
		for _, msg := range messages {
			text.WriteString(msg.Content)
			text.WriteByte(0)
		}
		checkGuestLifecycleSweep(t, sinkSentinel, marker, text.Bytes())
	}
	history, err := svc.Uses(t.Context(), sess.ProjectID, ref, 0)
	testutil.FailErr(t, "read withheld delivery", err)
	if reviewed != (mode != "silent") || len(history.Items) != 1 {
		t.Fatal("expected one reviewed recipient")
	}
	item := history.Items[0]
	if mode == "silent" {
		if item.Outcome != secretcap.UseResolved || item.Delivery != secretcap.DeliveryHandedOff || received.Load() != 1 || len(item.Recipients) != 0 {
			t.Fatal("silent release requires one delivery and no reviewed recipient")
		}
		if frontend == "python" {
			checkRecipientAdmission(t, server.URL)
		} else {
			var n int
			err := run.h.DB.QueryRowContext(t.Context(), "SELECT count(*) FROM authz_events WHERE session_id=? AND action='secret_chat_local_release' AND instr(detail_json,?)>0", run.session, server.URL).Scan(&n)
			testutil.FailErr(t, "read silent release evidence", err)
			if n == 0 {
				t.Fatal("native release evidence lacks its destination")
			}
		}
		return
	}
	if mode != "revoked" {
		if item.Outcome != secretcap.UseResolved || item.Delivery != secretcap.DeliveryHandedOff || received.Load() != 1 || len(item.Recipients) != 1 || item.Recipients[0].Label != server.URL {
			t.Fatalf("approved delivery has %d recipient labels and %d requests", len(item.Recipients), received.Load())
		}
		return
	}
	if received.Load() != 0 || item.Delivery != secretcap.DeliveryWithheld {
		t.Fatal("recipient approval did not revalidate the reference before delivery")
	}
}

func checkRecipientAdmission(t *testing.T, origin string) {
	t.Helper()
	body, err := os.ReadFile(filepath.Join(os.Getenv("LYCAON_CONFIG_DIR"), "portable-python", "receipts", "admissions.jsonl"))
	testutil.FailErr(t, "read Python admission evidence", err)
	for _, line := range bytes.Split(bytes.TrimSpace(body), []byte{'\n'}) {
		var row pythonevidence.LedgerAdmission
		testutil.FailErr(t, "decode admission", json.Unmarshal(line, &row))
		target := row.Record.Target
		if row.Record.Operation == "http.request" && target.RootID == strings.TrimPrefix(origin, "http://") && target.RelPath == "/resource" {
			return
		}
	}
	t.Fatal("Python admission evidence lacks its destination")
}

func TestPythonManagedDeliveryBeforeBody(t *testing.T) {
	run, sess := newSecretSinkRun(t)
	requirePythonHTTPRuntime(t, run)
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
	requirePythonHTTPRuntime(t, run)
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
