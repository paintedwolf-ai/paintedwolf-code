package toolhost

import (
	"context"
	"database/sql"
	"encoding/json"
	"maps"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/lycaon/lycaon/internal/credentialstore"
	"github.com/lycaon/lycaon/internal/credentialstore/credentialstoretest"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/hostcmd"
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
	svc := bundledPythonService(t)

	f := programtest.New(t, programtest.Options{})
	runner := &portablePythonRunner{boundary: f.Boundary}
	services := CommandServices{pythonRunner: runner, commandTool: &command.CommandTool{Programs: f.Runtime}}
	services.SetPortablePython(svc)
	services.setProgramExecutor(f.Runtime.Executor)
	f.Runtime.PortablePython = runner
	values := credentialstoretest.Open(t, credentialstore.Slot{
		Path: filepath.Join(t.TempDir(), credentialstore.VaultBasename), Namespace: credentialstore.NamespaceManagedSecrets, Context: "Python entry qualification",
	}, func(string) bool { return true })
	store := secretcap.NewWithStore(f.Database, values, nil)
	f.Runtime.Executor.Secrets.SetSecretResolver(store)

	direct := func(expected string) bool {
		t.Helper()
		raw, err := f.Invoke(t, t.Context(), "python", map[string]any{"code": "import os, sys; print(os.getenv('SERVICE_TOKEN', 'empty') == sys.argv[1])", "args": []string{expected}}, runner.Run)
		testutil.FailErr(t, "invoke direct Python", err)
		var out portablepython.ToolResponse
		testutil.FailErr(t, "decode direct Python result", json.Unmarshal([]byte(raw), &out))
		if !out.CleanCompletion || out.ExitCode != 0 {
			t.Fatal("direct Python did not complete the environment check")
		}
		return strings.TrimSpace(out.Stdout) == "True"
	}
	if !direct("empty") {
		t.Fatal("empty store supplied a guest binding")
	}
	meta, err := store.Generate(t.Context(), secretcap.GenerateRequest{ProjectID: testdbseed.DefaultProjectID, SessionID: f.Session,
		OperationID: "environment-entries", Name: "service token", Variable: "SERVICE_TOKEN", Scope: secretcap.ScopeProject, Purpose: "test environment delivery"})
	testutil.FailErr(t, "generate a managed binding", err)
	if !direct(meta.Reference) {
		t.Fatal("direct Python did not receive the stored reference")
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

type bindingReadCounter struct {
	db.Handle
	reads atomic.Int64
}

func (c *bindingReadCounter) QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	if strings.HasPrefix(query, "-- name: ListVisibleManagedSecrets ") {
		c.reads.Add(1)
	}
	return c.Handle.QueryContext(ctx, query, args...)
}

type bindingValueCounter struct {
	*credentialstore.Store
	reads atomic.Int64
}

func (c *bindingValueCounter) Get(id string) (credentialstore.SecretValue, bool) {
	c.reads.Add(1)
	return c.Store.Get(id)
}

func TestPythonBindingReadsPerCall(t *testing.T) {
	svc := bundledPythonService(t)

	f := programtest.New(t, programtest.Options{})
	runner := &portablePythonRunner{boundary: f.Boundary}
	services := CommandServices{pythonRunner: runner, commandTool: &command.CommandTool{Runner: hostcmd.NewRunner(), Boundary: f.Boundary, Programs: f.Runtime}}
	services.SetPortablePython(svc)
	services.setProgramExecutor(f.Runtime.Executor)
	counter := &bindingReadCounter{Handle: f.Database}
	values := &bindingValueCounter{Store: credentialstoretest.Open(t, credentialstore.Slot{
		Path: filepath.Join(t.TempDir(), credentialstore.VaultBasename), Namespace: credentialstore.NamespaceManagedSecrets, Context: "binding count",
	}, func(string) bool { return true })}
	store := secretcap.NewWithStore(counter, values, nil)
	f.Runtime.Executor.Secrets.SetSecretResolver(store)
	f.Runtime.PortablePython = runner

	for _, code := range []string{"print('ready')", "import os; list(os.environ); list(os.environ); os.getenv('MISSING'); print('ready')"} {
		before, valueBefore := counter.reads.Load(), values.reads.Load()
		raw, err := f.Invoke(t, t.Context(), "python", map[string]any{"code": code}, runner.Run)
		testutil.FailErr(t, "run Python for binding count", err)
		var out portablepython.ToolResponse
		testutil.FailErr(t, "decode Python result", json.Unmarshal([]byte(raw), &out))
		reads := counter.reads.Load() - before
		valueReads := values.reads.Load() - valueBefore
		t.Logf("direct Python metadata reads=%d value reads=%d", reads, valueReads)
		if reads != 1 || valueReads != 0 || !out.CleanCompletion || out.Stdout != "ready\n" {
			t.Fatalf("binding metadata reads %d, completed %t", reads, out.CleanCompletion)
		}
	}
	meta, err := store.Generate(t.Context(), secretcap.GenerateRequest{ProjectID: testdbseed.DefaultProjectID, SessionID: f.Session,
		OperationID: "binding-count", Name: "service token", Variable: "SERVICE_TOKEN", Scope: secretcap.ScopeProject, Purpose: "count guest binding access"})
	testutil.FailErr(t, "generate binding for program", err)
	ids := values.IDs()
	if len(ids) != 1 {
		t.Fatal("expected a single stored value version")
	}
	before := values.reads.Load()
	if _, ok := values.Get(ids[0]); !ok || values.reads.Load()-before != 1 {
		t.Fatal("value read control failed")
	}

	testutil.FailErr(t, "register native command", f.Runtime.Registry.Register("command", services.commandTool.Run))
	for _, step := range []string{"first", "second"} {
		probe := "import os\ndef test_environment():\n    assert os.environ['SERVICE_TOKEN'] == " + strconv.Quote(meta.Reference) + "\n    print('observed-" + step + "')\n"
		testutil.FailErr(t, "write program probe", os.WriteFile(filepath.Join(f.Dir, "test_"+step+".py"), []byte(probe), 0o600))
	}

	metadataBefore, valueBefore := counter.reads.Load(), values.reads.Load()
	raw, err := f.Invoke(t, t.Context(), "command", map[string]any{"command": "pytest -s -q test_first.py && pytest -s -q test_second.py"}, func(ctx context.Context, args map[string]any, tc tools.ToolContext) (string, error) {
		return f.Runtime.Executor.Invoke(ctx, "command", args, tc)
	})
	testutil.FailErr(t, "invoke multi-step command", err)
	var result command.ProgramOutcome
	testutil.FailErr(t, "decode multi-step result", json.Unmarshal([]byte(raw), &result))
	metadataReads, valueReads := counter.reads.Load()-metadataBefore, values.reads.Load()-valueBefore
	t.Logf("command with two managed pytest steps metadata reads=%d value reads=%d", metadataReads, valueReads)
	if result.State != "completed" || result.Status != 0 || !strings.Contains(result.Stdout, "observed-first") || !strings.Contains(result.Stdout, "observed-second") {
		t.Fatalf("multi-step command state %s status %d stop %s", result.State, result.Status, result.StopCode)
	}
	if metadataReads != 1 || valueReads != 0 {
		t.Fatal("program did not reuse one metadata-only binding snapshot")
	}

}
