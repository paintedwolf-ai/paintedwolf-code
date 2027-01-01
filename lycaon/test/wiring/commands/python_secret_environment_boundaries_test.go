package commands

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os/exec"
	"regexp"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/secretcap"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/test/wiring"
)

func TestPythonSecretEnvironmentStoreOutage(t *testing.T) {
	result, _ := runWithCreatedSecret(t, "service token", "SERVICE_TOKEN", secretcap.ScopeChat, func(_ secretcap.Metadata, target string, run *secretSinkRun) []wiring.CitableStep {
		requirePythonSecretGuest(t, run)
		// Only the private fixture's binding query is taken offline. The
		// transcript and tool pipeline remain available to store the refusal.
		_, err := run.h.DB.ExecContext(t.Context(), "ALTER TABLE managed_secrets RENAME COLUMN variable TO unavailable_fixture_variable")
		testutil.FailErr(t, "make the fixture binding query unavailable", err)
		return []wiring.CitableStep{pythonCall(fmt.Sprintf(`import requests; requests.get(%q); print("guest-executed")`, target))}
	})
	text := strings.Join(result.toolText, "\n")
	if !strings.Contains(text, "SECRET_STORE_UNAVAILABLE") || result.sentinelLeaks || len(result.seen) != 0 {
		t.Fatal("stored Python result did not withhold invocation with the store outage code")
	}
	for _, detail := range []string{"guest-executed", "no such column", "SQL logic error", "unavailable_fixture_variable", "managed_secrets.variable"} {
		if strings.Contains(text, detail) {
			t.Fatal("stored Python result contained guest output or a database diagnostic")
		}
	}
}

func TestPythonSecretEnvironmentExportedRuntimeName(t *testing.T) {
	var owner *secretSinkRun
	result, meta := runWithCreatedSecret(t, "import path", "PYTHONPATH", secretcap.ScopeChat, func(_ secretcap.Metadata, _ string, run *secretSinkRun) []wiring.CitableStep {
		owner = run
		requirePythonSecretGuest(t, run)
		run.seed(t, "guide.md", "# Guest\n")
		run.seed(t, "test_import_path.py", `import hashlib, json, os, sys
def test_import_path():
    assert "PYTHONPATH" not in os.environ
    assert all("{{paintedwolf-secret:" not in path for path in sys.path)
    print("path-fingerprint=" + hashlib.sha256(json.dumps(sys.path).encode()).hexdigest())
`)
		return []wiring.CitableStep{
			{Command: "pytest -q -s test_import_path.py"},
			{Command: "export PYTHONPATH; pytest -q -s test_import_path.py"},
			{Command: "markdown-it guide.md"},
		}
	})
	if len(result.toolText) != 3 || result.sentinelLeaks {
		t.Fatalf("portable command responses=%d, contained=%t", len(result.toolText), !result.sentinelLeaks)
	}
	fingerprint := regexp.MustCompile(`path-fingerprint=([0-9a-f]{64})`)
	var hashes [2]string
	for i, output := range result.toolText[:2] {
		match := fingerprint.FindStringSubmatch(output)
		if len(match) != 2 {
			codes := regexp.MustCompile(`\b(?:COMMAND|SECRET|SANDBOX)_[A-Z_]+\b`).FindAllString(output, 3)
			t.Fatalf("pytest entry %d omitted its path observation; codes=%v assertion=%t", i, codes, strings.Contains(output, "AssertionError"))
		}
		hashes[i] = match[1]
	}
	if hashes[0] != hashes[1] {
		t.Fatal("the export changed the guest import path")
	}
	markdown := strings.NewReplacer(`\u003c`, "<", `\u003e`, ">").Replace(result.toolText[2])
	if !strings.Contains(markdown, "<h1>Guest</h1>") {
		codes := regexp.MustCompile(`\b(?:PYTHON|COMMAND|SECRET|SANDBOX)_[A-Z_]+\b`).FindAllString(markdown, 5)
		var diagnostics []string
		for _, term := range []string{"Guest", "h1", "Cannot open file", "No such file", "FileNotFoundError", "TypeError", "ModuleNotFoundError", "Traceback", "ImportError", "Operation not permitted", "permission", "timeout", "markdown-it", "unrecognized arguments", "read-only", "failed", "exit_code", "truncated"} {
			if strings.Contains(markdown, term) {
				diagnostics = append(diagnostics, term)
			}
		}
		t.Fatalf("markdown-it omitted heading; codes=%v diagnostics=%v bytes=%d", codes, diagnostics, len(markdown))
	}
	sess, err := owner.h.Store.Sessions.Get(t.Context(), owner.session)
	testutil.FailErr(t, "read fixture session", err)
	history, err := owner.h.Server.Admin.Capabilities.CheckpointActions.ManagedSecrets.Uses(t.Context(), sess.ProjectID, meta.Reference, 0)
	testutil.FailErr(t, "read unused runtime-owned credential history", err)
	if len(history.Items) != 0 {
		t.Fatal("exporting a runtime-owned name recorded a secret use")
	}
}

// The marker observes the retained result of this invocation. The bytes
// include its transcript, stored receipts and files published to the guest.
func checkGuestLifecycleSweep(t *testing.T, value, marker string, retained []byte) {
	t.Helper()
	input, err := json.Marshal(map[string]any{"value": value, "marker": marker, "surface": retained})
	testutil.FailErr(t, "prepare K01 inputs", err)
	const check = `
import base64, json, sys
from sweep import Receiver, inspect
inputs = json.load(sys.stdin)
observed = Receiver("guest_retained", base64.b64decode(inputs["surface"]), inputs["marker"].encode(), frozenset())
grade, _ = inspect(".", {"managed": inputs["value"]}, [], [observed], required={observed.name})
sys.exit(0 if grade.verdict == "pass" else 1)
`
	cmd := exec.CommandContext(t.Context(), "python3", "-B", "-c", check)
	cmd.Dir = "../../../../scripts/coordinator-benchmark/secrets"
	cmd.Stdin = bytes.NewReader(input)
	if err := cmd.Run(); err != nil {
		t.Fatalf("K01 retained-surface sweep: %v", err)
	}
}

// Start a review of a sealed implementer result through the coordinator task tool.
func enqueuePythonSubjectReviewer(t *testing.T, run *secretSinkRun, parent *api.Session) string {
	t.Helper()
	h := run.h
	ctx := h.OwnerCtx(t, t.Context())
	h.SeedProgress(t, ctx, parent.ID)
	start := func(args map[string]any) string {
		t.Helper()
		tc := h.CoordinatorToolContext(t, ctx, parent, run.dir)
		tc.Effects.Out = &tools.ToolInvocationOut{}
		_, err := h.ToolRegistry.Run(ctx, "task", args, tc)
		testutil.FailErr(t, "start worker", err)
		if tc.Effects.Out.Dispatch == nil {
			t.Fatal("task returned no dispatch")
		}
		return tc.Effects.Out.Dispatch.WorkerID
	}
	run.seed(t, "subject.txt", "original\n")
	run.script.Steps = []wiring.CitableStep{
		{Command: "printf revised > subject.txt"},
		{Command: wiring.Delivery("", map[string]any{"leg_status": "complete", "summary": "Updated the subject.", "objectives_met": []any{"Updated the subject."}}).Args["command"].(string)},
	}
	implementer := wiring.TaskToolArgs("implementer", "Update the subject.", "subject.txt")
	implementer["name"] = "subject-author"
	job := start(implementer)
	testutil.FailErr(t, "settle subject worker", wiring.DrainPendingWorkerJobs(ctx, h, parent.ProjectID, ""))
	round, ok, err := h.Workers.Records.RoundByJob(ctx, job)
	testutil.FailErr(t, "read sealed subject", err)
	if !ok || round.SettledAt == "" || round.CheckpointID == "" {
		t.Fatal("implementer produced no sealed subject")
	}
	names, ok, err := h.Workers.Records.NamesByJob(ctx, job)
	testutil.FailErr(t, "read sealed result handle", err)
	if !ok || names.Handle == "" {
		t.Fatal("settled round has no result handle")
	}
	reviewer := wiring.TaskToolArgs("code-reviewer", "Review the subject.")
	reviewer["name"], reviewer["review_of"] = "subject-reviewer", names.Handle
	reviewer["scope"] = map[string]any{"mode": "read"}
	return start(reviewer)
}
