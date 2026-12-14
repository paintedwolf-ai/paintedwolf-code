package commands

import (
	"fmt"
	"regexp"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/secretcap"
	"github.com/lycaon/lycaon/internal/testutil"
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
		codes := regexp.MustCompile("[A-Z]+(?:_[A-Z]+)+").FindAllString(text, 4)
		t.Fatalf("expected a store outage before guest launch: results=%d codes=%v leaks=%v deliveries=%d", len(result.toolText), codes, result.sentinelLeaks, len(result.seen))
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
