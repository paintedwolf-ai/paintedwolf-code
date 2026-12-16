package commands

import (
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/portablepython"
	"github.com/lycaon/lycaon/internal/secretcap"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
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

func guestStdout(t *testing.T, run *secretSinkRun, tc tools.ToolContext, code string, args ...string) string {
	t.Helper()
	tc.Identity.ToolCallID = uuid.NewString()
	answer, err := run.h.ToolRegistry.Run(t.Context(), "python", map[string]any{"code": code, "args": args}, tc)
	testutil.FailErr(t, "invoke Python", err)
	var resp portablepython.ToolResponse
	testutil.FailErr(t, "decode guest result", json.Unmarshal([]byte(answer), &resp))
	if strings.Contains(answer, sinkSentinel) || resp.ExitCode != 0 || !resp.CleanCompletion {
		t.Fatalf("guest outcome: exit %d, clean %t, stderr bytes %d", resp.ExitCode, resp.CleanCompletion, len(resp.Stderr))
	}
	return resp.Stdout
}

func TestPythonSecretEnvironmentP4(t *testing.T) {
	run, sess := newSecretSinkRun(t)
	requirePythonSecretGuest(t, run)
	tc := run.h.CoordinatorToolContext(t, t.Context(), sess, run.dir)
	const keys = "import os; print(sorted(os.environ))"
	const baseNames = "['PYTHONDONTWRITEBYTECODE', 'TEMP', 'TMP', 'TMPDIR', 'output', 'scratch']\n"
	if got := guestStdout(t, run, tc, keys); got != baseNames {
		t.Fatalf("empty chat environment names = %q, want %q", got, baseNames)
	}
	project, err := putPythonVariable(t, run, sess, "project password", "GRAFANA_PASS", secretcap.ScopeProject)
	testutil.FailErr(t, "seed project variable", err)
	chat, err := putPythonVariable(t, run, sess, "chat password", "GRAFANA_PASS", secretcap.ScopeChat)
	testutil.FailErr(t, "seed chat variable", err)
	_, err = putPythonVariable(t, run, sess, "Grafana admin password", "", secretcap.ScopeChat)
	testutil.FailErr(t, "seed derived variable", err)
	if got := guestStdout(t, run, tc, keys); got != "['GRAFANA_ADMIN_PASSWORD', 'GRAFANA_PASS', 'PYTHONDONTWRITEBYTECODE', 'TEMP', 'TMP', 'TMPDIR', 'output', 'scratch']\n" {
		t.Fatal("stored explicit and derived names missing from guest")
	}
	const inspect = `import os, sys
ref = os.environ["GRAFANA_PASS"]
assert ref == sys.argv[1] == os.getenv("GRAFANA_PASS") == os.environ.get("GRAFANA_PASS")
assert len(ref) == 59 and ref[:2] == "{{"
assert os.getenv("NOPE") is None
try:
    os.environ["NOPE"]
except KeyError:
    print("OK", "GRAFANA_ADMIN_PASSWORD" in os.environ)
`
	if guestStdout(t, run, tc, inspect, chat.Reference) != "OK True\n" {
		t.Fatal("chat shadowing, opacity or absent variable differs")
	}
	sibling, err := run.h.Store.Sessions.Create(t.Context(), wire.CreateSessionRequest{ProjectID: sess.ProjectID}, sess.ProjectID)
	testutil.FailErr(t, "create sibling chat", err)
	siblingTC := run.h.CoordinatorToolContext(t, t.Context(), sibling, run.dir)
	if guestStdout(t, run, siblingTC, inspect, project.Reference) != "OK False\n" {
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
	if !errors.As(err, &rejected) || rejected.Code != policycode.SecretVariableInvalid {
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
	var samples [2][]time.Duration
	for round := range 8 {
		for n := range 2 {
			group := (round + n) % 2
			start := time.Now()
			out := guestStdout(t, run, tcs[group], `print("ready")`)
			if out != "ready\n" {
				t.Fatal("startup probe failed")
			}
			if round > 0 {
				samples[group] = append(samples[group], time.Since(start))
			}
		}
	}
	for i := range samples {
		sort.Slice(samples[i], func(a, b int) bool { return samples[i][a] < samples[i][b] })
	}
	t.Logf("guest startup samples zero=%v sixty_four=%v", samples[0], samples[1])
	t.Logf("median guest startup zero=%v sixty_four=%v", samples[0][3], samples[1][3])
}

func TestPythonSecretVariableQueryPosition(t *testing.T) {
	run, sess := newSecretSinkRun(t)
	requirePythonSecretGuest(t, run)
	_, err := putPythonVariable(t, run, sess, "Grafana password", "GRAFANA_PASS", secretcap.ScopeChat)
	testutil.FailErr(t, "create guest variable", err)
	target, requests := startSecretUseRecorder(t, run)
	tc := run.h.CoordinatorToolContext(t, t.Context(), sess, run.dir)
	tc.Identity.ToolCallID = uuid.NewString()
	var stop *toolrejection.ToolReject
	tc.Effects.ReportTerminalStop = func(r *toolrejection.ToolReject) { stop = r }
	code := fmt.Sprintf(`import os, requests; requests.get(%q, params={"t": os.environ["GRAFANA_PASS"]})`, target)
	result, err := run.h.ToolRegistry.Run(t.Context(), "python", map[string]any{"code": code}, tc)
	testutil.FailErr(t, "invoke Python with query parameter", err)
	if stop == nil || stop.Code != policycode.SecretReferenceOutsideSink || stop.Data["secret_request_position"] != "url" {
		t.Fatal("query parameter did not return the typed URL refusal")
	}
	if len(requests()) != 0 || strings.Contains(result, sinkSentinel) {
		t.Fatal("query refusal did not contain the credential")
	}
}
