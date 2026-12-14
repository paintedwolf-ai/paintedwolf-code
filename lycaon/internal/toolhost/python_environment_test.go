package toolhost

import (
	"encoding/json"
	"maps"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/credentialstore"
	"github.com/lycaon/lycaon/internal/credentialstore/credentialstoretest"
	"github.com/lycaon/lycaon/internal/portablepython"
	"github.com/lycaon/lycaon/internal/programtest"
	"github.com/lycaon/lycaon/internal/secretcap"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolexecution"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native/command"
)

func TestGuestEnvironmentPreservesProgramExportsAndRuntimeNames(t *testing.T) {
	snapshot := map[string]string{"TMPDIR": "ignored", "TMP": "ignored", "TEMP": "ignored", "PYTHONDONTWRITEBYTECODE": "ignored", "PYTHONPATH": "ignored", "PYTHONUSERBASE": "ignored", "PYTHONSTARTUP": "ignored", "GRAFANA_PASS": "reference", "OTHER": "bound"}
	ctx := toolexecution.WithSecretBindings(t.Context(), snapshot)
	got, err := guestEnvironment(ctx, nil, tools.ToolContext{}, map[string]string{"TOKEN": "reference", "OTHER": "exported"})
	if err != nil || !maps.Equal(got, map[string]string{"GRAFANA_PASS": "reference", "TOKEN": "reference", "OTHER": "exported"}) {
		t.Fatal("guest environment disagrees with visible and exported names")
	}
	if snapshot["OTHER"] != "bound" {
		t.Fatal("program export mutated the invocation binding snapshot")
	}
}

func TestGuestEnvironmentRunnerEntries(t *testing.T) {
	image, err := portablepython.DiscoverImageDir()
	if err != nil && os.Getenv("PW_REQUIRE_NATIVE_QUAL") != "1" && os.Getenv(portablepython.EnvImageDir) == "" {
		t.Skip("staged portable Python image unavailable")
	}
	testutil.FailErr(t, "discover portable Python image", err)
	svc, err := portablepython.NewService(t.Context(), portablepython.ServiceConfig{ImageDir: image, ScratchRoot: t.TempDir()})
	testutil.FailErr(t, "open portable Python service", err)
	t.Cleanup(func() { testutil.FailErr(t, "close portable Python service", svc.Close(t.Context())) })

	f := programtest.New(t, programtest.Options{})
	runner := &PortablePythonRunner{boundary: f.Boundary}
	services := CommandServices{pythonRunner: runner, commandTool: &command.CommandTool{Programs: f.Runtime}}
	services.SetPortablePython(svc)
	services.setProgramExecutor(f.Runtime.Executor)
	f.Runtime.PortablePython = runner
	for _, script := range []struct{ name, result string }{{"probe.py", "plain"}, {" probe.py ", "literal"}} {
		probe := "import os\nprint(" + strconv.Quote(script.result) + ", os.getenv('BOUND_NAME'), os.getenv('LOCAL_NAME'))\n"
		testutil.FailErr(t, "seed distinct scripts", os.WriteFile(filepath.Join(f.Dir, script.name), []byte(probe), 0o600))
	}
	rawScript, err := f.CallArgs(t, t.Context(), map[string]any{
		"command":        "LOCAL_NAME=private; export BOUND_NAME='as supplied'; python3 ' probe.py '",
		"python_runtime": command.PythonRuntimeBundled,
	})
	testutil.FailErr(t, "invoke quoted script", err)
	var scriptOutcome command.ProgramOutcome
	testutil.FailErr(t, "decode script result", json.Unmarshal([]byte(rawScript), &scriptOutcome))
	if scriptOutcome.State != "completed" || scriptOutcome.Status != 0 || strings.TrimSpace(scriptOutcome.Stdout) != "literal as supplied None" {
		t.Fatalf("literal script and exported environment: %+v", scriptOutcome)
	}

	values := credentialstoretest.Open(t, credentialstore.Slot{
		Path: filepath.Join(t.TempDir(), credentialstore.VaultBasename), Namespace: credentialstore.NamespaceManagedSecrets, Context: "Python entry qualification",
	}, func(string) bool { return true })
	store := secretcap.NewWithStore(f.Database, values, nil)
	f.Runtime.Executor.Secrets.SetSecretResolver(store)

	checkBinding := func(expected string) bool {
		t.Helper()
		testutil.FailErr(t, "seed expected reference", os.WriteFile(filepath.Join(f.Dir, "expected.txt"), []byte(expected), 0o600))
		raw, err := f.CallArgs(t, t.Context(), map[string]any{
			"command":        "python3 - <<'PY'\nimport os\nprint(os.getenv('SERVICE_TOKEN', 'empty') == open('expected.txt').read())\nPY",
			"python_runtime": "bundled",
		})
		testutil.FailErr(t, "invoke bundled Python", err)
		var out command.ProgramOutcome
		testutil.FailErr(t, "decode Python command", json.Unmarshal([]byte(raw), &out))
		if out.State != "completed" || out.Status != 0 {
			t.Fatalf("Python failed with %s / %d / %s", out.State, out.Status, out.StopCode)
		}
		return strings.TrimSpace(out.Stdout) == "True"
	}
	if !checkBinding("empty") {
		t.Fatal("empty store supplied a guest binding")
	}
	meta, err := store.Generate(t.Context(), secretcap.GenerateRequest{ProjectID: testdbseed.DefaultProjectID, SessionID: f.Session,
		OperationID: "environment-entries", Name: "service token", Variable: "SERVICE_TOKEN", Scope: secretcap.ScopeProject, Purpose: "test environment delivery"})
	testutil.FailErr(t, "generate a managed binding", err)
	if !checkBinding(meta.Reference) {
		t.Fatal("bundled Python did not receive the stored reference")
	}
	probe := "import os\ndef test_environment():\n    assert os.environ['SERVICE_TOKEN'] == " + strconv.Quote(meta.Reference) + "\n    print('reference-matches')\n"
	testutil.FailErr(t, "seed pytest binding probe", os.WriteFile(filepath.Join(f.Dir, "test_environment.py"), []byte(probe), 0o600))
	raw, err := f.Call(t, t.Context(), "pytest -s -q test_environment.py")
	testutil.FailErr(t, "invoke pytest through command", err)
	var out command.ProgramOutcome
	testutil.FailErr(t, "decode pytest result", json.Unmarshal([]byte(raw), &out))
	if out.State != "completed" || out.Status != 0 || !strings.Contains(out.Stdout, "reference-matches") {
		t.Fatalf("pytest did not observe the stored reference, state %s status %d stop %s", out.State, out.Status, out.StopCode)
	}
	history, err := store.Uses(t.Context(), testdbseed.DefaultProjectID, meta.Reference, 0)
	testutil.FailErr(t, "read managed use history", err)
	if history.Count != 0 {
		t.Fatal("reading the reference in the guest recorded a recipient delivery")
	}
}
