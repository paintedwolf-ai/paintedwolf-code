package commands

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/secretcap"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/pycommandfixture"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	wire "github.com/lycaon/lycaon/pkg/api"
)

func requirePythonSecretGuest(t *testing.T, run *secretSinkRun) {
	t.Helper()
	requirePythonHTTPRuntime(t, run)
}

func putPythonVariable(t *testing.T, run *secretSinkRun, sess *wire.Session, name, variable, scope string) (secretcap.Metadata, error) {
	t.Helper()
	result, err := run.h.Server.Admin.Capabilities.CheckpointActions.ManagedSecrets.Put(t.Context(), secretcap.PutRequest{
		ProjectID: sess.ProjectID, ChatSessionID: sess.ID, SessionID: sess.ID, OperationID: uuid.NewString(), Name: name, Variable: variable, Purpose: "Python environment qualification", Scope: scope, Origin: secretcap.OriginGenerated, Format: secretcap.FormatAlphanumeric, EntropyBits: 128, Value: sinkSentinel,
	})
	return result.Metadata, err
}

func guestCommand(t *testing.T, ctx context.Context, run *secretSinkRun, tc tools.ToolContext, code string) string {
	t.Helper()
	tc.Identity.ToolCallID = uuid.NewString()
	tc.Turn.TurnSurfaceID = toolcontract.SurfaceImplementInvestigate
	tc.Turn.TurnOfferedToolNames = []string{"command"}
	tc.Source.SourceWorkspaceKind = wire.SourceWorkspaceKindProject
	answer, err := pycommandfixture.Run(t, ctx, run.h.ToolRegistry, run.h.Sessions.Invocations, pythonSource(code), tc)
	testutil.FailErr(t, "invoke bundled Python", err)
	return answer
}

func guestStdout(t *testing.T, run *secretSinkRun, tc tools.ToolContext, code string) string {
	t.Helper()
	answer := guestCommand(t, t.Context(), run, tc, code)
	resp := run.h.SettledCommandOutcome(t, tc.Identity.SessionID, answer)
	if strings.Contains(answer, sinkSentinel) || strings.Contains(resp.Stdout+resp.Stderr, sinkSentinel) || resp.Status != 0 || len(resp.PythonRuntimes) != 1 || !resp.PythonRuntimes[0].CleanCompletion {
		t.Fatalf("guest outcome: exit %d, stop %s, stderr bytes %d", resp.Status, resp.StopCode, len(resp.Stderr))
	}
	return resp.Stdout
}

func TestPythonSecretEnvironmentP4(t *testing.T) {
	run, sess := newSecretSinkRun(t)
	requirePythonSecretGuest(t, run)
	tc := run.h.CoordinatorToolContext(t, t.Context(), sess, run.dir)
	t.Setenv("PW_TEST_PRIVATE_HOST_NAME", "hidden")
	const keys = "import os; print(sorted(k for k in os.environ if k.startswith('GRAFANA_') or k=='PW_TEST_PRIVATE_HOST_NAME'))"
	const baseNames = "[]\n"
	if got := guestStdout(t, run, tc, keys); got != baseNames {
		t.Fatal("host or unbound names available to the guest")
	}
	project, err := putPythonVariable(t, run, sess, "project password", "GRAFANA_PASS", secretcap.ScopeProject)
	testutil.FailErr(t, "seed project variable", err)
	chat, err := putPythonVariable(t, run, sess, "chat password", "GRAFANA_PASS", secretcap.ScopeChat)
	testutil.FailErr(t, "seed chat variable", err)
	_, err = putPythonVariable(t, run, sess, "Grafana admin password", "", secretcap.ScopeChat)
	testutil.FailErr(t, "seed derived variable", err)
	if got := guestStdout(t, run, tc, keys); got != "['GRAFANA_ADMIN_PASSWORD', 'GRAFANA_PASS']\n" {
		t.Fatal("stored explicit and derived names missing from guest")
	}
	const inspect = `import os
ref = os.environ["GRAFANA_PASS"]
assert ref == open("expected-ref.txt").read() == os.getenv("GRAFANA_PASS") == os.environ.get("GRAFANA_PASS")
assert len(ref) == 59 and ref[:2] == "{{"
assert os.getenv("NOPE") is None
try:
    os.environ["NOPE"]
except KeyError:
    print("OK", "GRAFANA_ADMIN_PASSWORD" in os.environ)
`
	run.seed(t, "expected-ref.txt", chat.Reference)
	if guestStdout(t, run, tc, inspect) != "OK True\n" {
		t.Fatal("chat shadowing, opacity or absent variable differs")
	}
	sibling, err := run.h.Store.Sessions.Create(t.Context(), wire.CreateSessionRequest{ProjectID: sess.ProjectID}, sess.ProjectID)
	testutil.FailErr(t, "create sibling chat", err)
	siblingTC := run.h.CoordinatorToolContext(t, t.Context(), sibling, run.dir)
	run.seed(t, "expected-ref.txt", project.Reference)
	if guestStdout(t, run, siblingTC, inspect) != "OK False\n" {
		t.Fatal("sibling saw a chat binding")
	}
	otherProject := uuid.NewString()
	otherRoot := t.TempDir()
	testdbseed.InsertProjectRoot(t, run.h.DB, otherProject, otherRoot)
	other, err := run.h.Store.Sessions.Create(t.Context(), wire.CreateSessionRequest{ProjectID: otherProject}, otherProject)
	testutil.FailErr(t, "create chat in another project", err)
	otherTC := run.h.CoordinatorToolContext(t, t.Context(), other, otherRoot)
	if guestStdout(t, run, otherTC, keys) != baseNames {
		t.Fatal("second project saw bindings from the first project")
	}
	_, err = run.h.ToolRegistry.Run(t.Context(), "secret_generate", map[string]any{"name": "scratch variable", "purpose": "verify reserved variable handling", "variable": "TMPDIR"}, tc)
	var rejected *toolrejection.ToolReject
	if !errors.As(err, &rejected) || rejected.Code != "SECRET_VARIABLE_INVALID" {
		t.Fatal("secret_generate did not return the companion reservation code for TMPDIR")
	}
	_, err = putPythonVariable(t, run, sess, "scratch", "TMPDIR", secretcap.ScopeChat)
	if !errors.Is(err, secretcap.ErrInvalidVariable) {
		t.Fatal("companion naming policy did not reserve TMPDIR")
	}
	_, err = putPythonVariable(t, run, sess, "import path", "PYTHONPATH", secretcap.ScopeChat)
	testutil.FailErr(t, "seed runtime-owned import path", err)
	derived, err := putPythonVariable(t, run, sess, "pythonstartup", "", secretcap.ScopeChat)
	testutil.FailErr(t, "derive runtime-owned startup name", err)
	if derived.Variable != "PYTHONSTARTUP" {
		t.Fatal("fixture did not yield the stored startup name")
	}
	if guestStdout(t, run, tc, `import os; print("PYTHONPATH" in os.environ, "PYTHONSTARTUP" in os.environ)`) != "False False\n" {
		t.Fatal("runtime-owned names appeared")
	}
	if guestStdout(t, run, tc, `import os; print(os.environ["TMPDIR"].startswith("/") and os.environ["TMPDIR"] == os.environ["TEMP"])`) != "True\n" {
		t.Fatal("scratch environment differed")
	}
}

func TestPythonSecretEnvironmentStartup(t *testing.T) {
	run, sess := newSecretSinkRun(t)
	requirePythonSecretGuest(t, run)
	empty, err := run.h.Store.Sessions.Create(t.Context(), wire.CreateSessionRequest{ProjectID: sess.ProjectID}, sess.ProjectID)
	testutil.FailErr(t, "create empty chat", err)
	tcs := []tools.ToolContext{run.h.CoordinatorToolContext(t, t.Context(), empty, run.dir), run.h.CoordinatorToolContext(t, t.Context(), sess, run.dir)}
	for i := range 64 {
		name := fmt.Sprintf("TOKEN_%02d", i)
		_, err := putPythonVariable(t, run, sess, name, name, secretcap.ScopeChat)
		testutil.FailErr(t, "seed startup measurement", err)
	}
	const probe = "import os; print(sum(name.startswith('TOKEN_') for name in os.environ))"
	for _, i := range []int{0, 1, 0} {
		if got := guestStdout(t, run, tcs[i], probe); got != fmt.Sprintf("%d\n", 64*i) {
			t.Fatalf("guest startup projected incorrect binding count for session %d", i)
		}
	}
}

func TestPythonSecretVariableQueryPosition(t *testing.T) {
	run, sess := newSecretSinkRun(t)
	requirePythonSecretGuest(t, run)
	_, err := putPythonVariable(t, run, sess, "Grafana password", "GRAFANA_PASS", secretcap.ScopeChat)
	testutil.FailErr(t, "create guest variable", err)
	target, requests := startSecretUseRecorder(t, run)
	tc := run.h.CoordinatorToolContext(t, t.Context(), sess, run.dir)
	code := fmt.Sprintf(`import os, requests; requests.get(%q, params={"t": os.environ["GRAFANA_PASS"]})`, target)
	result := guestCommand(t, t.Context(), run, tc, code)
	stop := run.h.SettledCommandOutcome(t, run.session, result).Refusal
	if stop == nil || stop.Code != "SECRET_REFERENCE_OUTSIDE_SINK" || stop.Details["secret_request_position"] != "url" {
		t.Fatal("query parameter did not return the typed URL refusal")
	}
	if len(requests()) != 0 || strings.Contains(result, sinkSentinel) {
		t.Fatal("query refusal did not contain the credential")
	}
}
