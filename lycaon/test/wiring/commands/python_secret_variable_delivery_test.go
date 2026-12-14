package commands

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/presence"
	"github.com/lycaon/lycaon/internal/secretcap"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools/native/command"
	wire "github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/test/wiring"
)

func jsonSecretReceiver(t *testing.T, run *secretSinkRun, matched *atomic.Int32) string {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var data struct{ Token string }
		if err := json.NewDecoder(r.Body).Decode(&data); err == nil && data.Token == sinkSentinel {
			matched.Add(1)
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(server.Close)
	port := server.Listener.Addr().(*net.TCPAddr).Port
	if !grantLoopbackConnect(run.h, run.session, []uint16{uint16(port)}, "json-recorder") {
		t.Fatal("grant JSON recorder")
	}
	return server.URL
}

func TestPythonSecretVariableDelivery(t *testing.T) {
	var matched atomic.Int32
	result, _ := runWithCreatedSecret(t, "Grafana password", "GRAFANA_PASS", secretcap.ScopeChat, func(meta secretcap.Metadata, url string, run *secretSinkRun) []wiring.CitableStep {
		requirePythonSecretGuest(t, run)
		jsonURL := jsonSecretReceiver(t, run, &matched)
		basic := fmt.Sprintf(`import os, requests
r = requests.get(%q, auth=("admin", os.environ["GRAFANA_PASS"]))
print(r.status_code, len(os.environ["GRAFANA_PASS"]))`, url)
		pytest := fmt.Sprintf(`import os, requests
def test_variable():
    ref = os.environ["GRAFANA_PASS"]
    assert len(ref) == 59 and os.environ["TOKEN"] == ref
    assert requests.get(%q, auth=("admin", ref)).status_code == 200
`, url)
		run.seed(t, "test_secret_environment.py", pytest)
		return []wiring.CitableStep{
			pythonCall(basic),
			pythonCall(fmt.Sprintf(`import os, requests; print(requests.get(%q, headers={"Authorization":"Bearer "+os.getenv("GRAFANA_PASS")}).status_code)`, url)),
			pythonCall(fmt.Sprintf(`import os, requests; print(requests.post(%q, json={"token":os.environ["GRAFANA_PASS"]}).status_code)`, jsonURL)),
			{Command: `TOKEN="$GRAFANA_PASS" pytest -s -q test_secret_environment.py`},
			{Command: `curl -s -u admin:"$GRAFANA_PASS" ` + url},
			{Command: `echo "${#GRAFANA_PASS}"`},
		}
	})
	if result.sentinelLeaks || matched.Load() != 1 || len(result.seen) != 4 {
		t.Fatalf("containment or delivery counts differed: HTTP %d JSON %d", len(result.seen), matched.Load())
	}
	for i, want := range []string{"Basic(decoded) admin:" + sinkSentinel, "Bearer " + sinkSentinel, "Basic(decoded) admin:" + sinkSentinel, "Basic(decoded) admin:" + sinkSentinel} {
		if result.seen[i] != want {
			t.Fatalf("delivery %d differed", i)
		}
	}
	if !strings.Contains(strings.Join(result.toolText, "\n"), "SECRET_VALUE_OPAQUE") {
		t.Fatal("shell length did not retain its opacity refusal")
	}
}

func TestPythonSecretVariableDenied(t *testing.T) {
	for _, reason := range []string{"SECRET_REFERENCE_OUTSIDE_SINK", "SECRET_REFERENCE_REVOKED", "SECRET_REFERENCE_AGENT_USE_EXPIRED"} {
		t.Run(reason, func(t *testing.T) {
			result, _ := runWithCreatedSecret(t, "Grafana password", "GRAFANA_PASS", secretcap.ScopeChat, func(meta secretcap.Metadata, url string, run *secretSinkRun) []wiring.CitableStep {
				requirePythonSecretGuest(t, run)
				service := run.h.Server.Admin.Capabilities.CheckpointActions.ManagedSecrets
				variable := "GRAFANA_PASS"
				code := `requests.get(%q, auth=("admin", os.environ[%q]))`
				switch reason {
				case "SECRET_REFERENCE_OUTSIDE_SINK":
					code = `requests.get(%q, params={"t": os.environ[%q]})`
				case "SECRET_REFERENCE_REVOKED":
					_, err := service.RevokeByAgent(t.Context(), testdbseed.DefaultProjectID, run.session, meta.Reference)
					testutil.FailErr(t, "revoke guest binding", err)
				case "SECRET_REFERENCE_AGENT_USE_EXPIRED":
					variable = "EXPIRED_PASS"
					_, err := service.Put(t.Context(), secretcap.PutRequest{ProjectID: testdbseed.DefaultProjectID, ChatSessionID: run.session, SessionID: run.session, Name: "expired password", Variable: variable, Purpose: "expiry check", Scope: secretcap.ScopeChat, Origin: secretcap.OriginGenerated, EntropyBits: 128, Format: secretcap.FormatAlphanumeric, OperationID: uuid.NewString(), Value: sinkSentinel, AgentUseTTL: time.Nanosecond})
					testutil.FailErr(t, "seed expired guest binding", err)
				}
				return []wiring.CitableStep{pythonCall("import os, requests; " + fmt.Sprintf(code, url, variable))}
			})
			if result.sentinelLeaks || len(result.seen) != 0 || !strings.Contains(strings.Join(result.toolText, "\n"), reason) {
				t.Fatalf("expected %s with zero deliveries; got %d deliveries", reason, len(result.seen))
			}
		})
	}
}

func TestPythonRuntimeOwnedReferenceDelivers(t *testing.T) {
	for _, tc := range []struct{ name, explicit, stored string }{
		{"import path", "PYTHONPATH", "PYTHONPATH"},
		{"pythonstartup", "", "PYTHONSTARTUP"},
	} {
		t.Run(tc.stored, func(t *testing.T) {
			result, _ := runWithCreatedSecret(t, tc.name, tc.explicit, secretcap.ScopeChat, func(meta secretcap.Metadata, url string, run *secretSinkRun) []wiring.CitableStep {
				requirePythonSecretGuest(t, run)
				if meta.Variable != tc.stored {
					t.Fatal("unexpected stored runtime-owned variable name")
				}
				return []wiring.CitableStep{pythonFile(t, run, fmt.Sprintf(`import os, requests; assert %q not in os.environ; print(requests.get(%q, auth=("admin", %q)).status_code)`, tc.stored, url, meta.Reference))}
			})
			if len(result.seen) != 1 || result.seen[0] != "Basic(decoded) admin:"+sinkSentinel || result.sentinelLeaks {
				t.Fatal("retained reference to runtime-owned name did not deliver")
			}
		})
	}
}

func TestPythonSecretVariableRotation(t *testing.T) {
	const next = "rotated-guest-credential-v2"
	publicKey, privateKey, err := ed25519.GenerateKey(rand.Reader)
	testutil.FailErr(t, "create isolated presence fixture", err)
	t.Setenv(presence.PublicKeyEnv, base64.RawURLEncoding.EncodeToString(publicKey))
	run, sess := newSecretSinkRun(t)
	requirePythonSecretGuest(t, run)
	initial, err := putPythonVariable(t, run, sess, "Grafana password", "GRAFANA_PASS", secretcap.ScopeChat)
	testutil.FailErr(t, "create variable", err)
	target, received := startSecretUseRecorder(t, run)
	call := pythonCall(fmt.Sprintf(`import os, requests; assert len(os.environ["GRAFANA_PASS"]) == 59; print(requests.get(%q, auth=("admin",os.environ["GRAFANA_PASS"])).status_code)`, target))
	rotated := call
	var rotateErr error
	rotated.Text = func(_ modelcall.CompletionRequest) string {
		_, rotateErr = run.h.Server.Admin.Capabilities.CheckpointActions.ManagedSecrets.ReplaceValue(t.Context(), secretcap.ReplaceValueRequest{
			ProjectID: sess.ProjectID, Reference: initial.Reference, Value: next,
		})
		return ""
	}
	run.script.Steps = []wiring.CitableStep{call, rotated}
	done := make(chan error, 1)
	go func() {
		_, err := run.h.Sessions.Manager.Submissions.Prompt(t.Context(), run.session, "check the rotated credential")
		done <- err
	}()
	checkpoints := run.h.Sessions.Checkpoints.(*hitl.Checkpoints)
	owner := run.h.OwnerCtx(t, t.Context())
	kind := wire.CheckpointKindToolApproval
	verified := false
	var promptErr error
	testutil.WaitFor(t, "finish both requests", func() bool {
		select {
		case promptErr = <-done:
			return true
		default:
		}
		pending, err := checkpoints.ListPending(t.Context(), run.session, &kind)
		testutil.FailErr(t, "list pending cards", err)
		for _, card := range pending {
			option := card.ToolApproval.Plan.RecommendedOptionID
			challenge, err := checkpoints.Presence.BeginUnlockChallenge(owner, run.session, card.ID, option, "main")
			if errors.Is(err, hitl.ErrPresenceNotRequired) {
				_, err = checkpoints.Authority.ResolveApprovalOption(owner, run.session, card.ID, option)
			} else if err == nil {
				auth := presence.AuthenticatorMacOS
				if runtime.GOOS == "linux" {
					auth = presence.AuthenticatorLinux
				}
				signature := ed25519.Sign(privateKey, presence.SigningMessage(challenge.ProofPayload, auth))
				proof := presence.Proof{ChallengeID: challenge.ID, Authenticator: auth, Signature: base64.RawURLEncoding.EncodeToString(signature)}
				_, err = checkpoints.Authority.ResolveApprovalOptionBy(owner, run.session, card.ID, option, hitl.AttestedApproval(proof))
				verified = err == nil
			}
			testutil.FailErr(t, "approve request", err)
		}
		return false
	})
	testutil.FailErr(t, "rotate credential", rotateErr)
	testutil.FailErr(t, "run rotation prompt", promptErr)
	seen := received()
	if !verified || len(seen) != 2 || seen[0] != "Basic(decoded) admin:"+sinkSentinel || seen[1] != "Basic(decoded) admin:"+next {
		t.Fatal("rotation did not preserve script and update reviewed delivery")
	}
	messages, err := run.h.Store.Transcript.GetMessages(t.Context(), run.session)
	testutil.FailErr(t, "read transcript", err)
	for _, message := range messages {
		if strings.Contains(message.Content, sinkSentinel) || strings.Contains(message.Content, next) {
			t.Fatal("transcript contains a protected value")
		}
	}
}

func TestPythonHostInterpreterExports(t *testing.T) {
	result, _ := runWithCreatedSecret(t, "Grafana password", "GRAFANA_PASS", secretcap.ScopeChat, func(_ secretcap.Metadata, _ string, _ *secretSinkRun) []wiring.CitableStep {
		const probe = `python3 -c 'import os; print("GRAFANA_PASS" in os.environ)'`
		host := func(source string) wiring.CitableStep {
			return wiring.CitableStep{Tool: "command", Args: map[string]any{"command": source, "python_runtime": command.PythonRuntimePath}}
		}
		return []wiring.CitableStep{host(probe), host("export GRAFANA_PASS; " + probe)}
	})
	for i, want := range []string{"False", "True"} {
		if len(result.toolText) != 2 || result.sentinelLeaks {
			t.Fatal("unexpected interpreter receipts")
		}
		_, raw, found := strings.Cut(result.toolText[i], "\n")
		var outcome struct {
			Stdout string `json:"stdout"`
			Status int    `json:"status"`
		}
		if !found || json.Unmarshal([]byte(raw), &outcome) != nil || outcome.Status != 0 || strings.TrimSpace(outcome.Stdout) != want {
			t.Fatalf("host interpreter export step %d differed", i)
		}
	}
}
