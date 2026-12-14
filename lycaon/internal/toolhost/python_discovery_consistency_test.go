//go:build darwin || linux

package toolhost

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	lyexec "github.com/lycaon/lycaon/internal/exec"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools/native/command"
)

func TestRealDispatcherPythonDiscoveryConsistency(t *testing.T) {
	f := newComposedProgramFixture(t)
	binDir := t.TempDir()
	py3Path := filepath.Join(binDir, "python3")
	testutil.FailErr(t, "write controlled python3", os.WriteFile(py3Path, []byte("#!/bin/sh\nexit 0\n"), 0o755))
	lyexec.SetResolvedPathSource(func() string { return binDir })
	t.Cleanup(func() { lyexec.SetResolvedPathSource(nil) })

	runDiscovery := func(t *testing.T, source, runtime string) command.ProgramOutcome {
		t.Helper()
		args := map[string]any{"command": source}
		if runtime != "" {
			args["python_runtime"] = runtime
		}
		raw, err := f.CallArgs(t, t.Context(), args)
		testutil.FailErr(t, "run "+source+" ("+runtime+")", err)
		var out command.ProgramOutcome
		testutil.FailErr(t, "decode outcome", json.Unmarshal([]byte(raw), &out))
		if out.State != "completed" || out.Status != 0 {
			t.Fatalf("%s (%s): state=%s status=%d stderr=%q", source, runtime, out.State, out.Status, out.Stderr)
		}
		return out
	}

	// With bundled Python runner attached: auto & bundled report bundled without fabricated host path;
	// type -a appends the controlled PATH executable; explicit path resolves strictly through PATH.
	f.Runtime.PortablePython = bundledToolPythonRunner{}
	if got := runDiscovery(t, "which python3", "auto").Stdout; got != "python3\n" {
		t.Fatalf("auto which python3 = %q, want python3\\n", got)
	}
	if got := runDiscovery(t, "type python3", "auto").Stdout; got != "python3 is bundled Python (inline/scratch) or PATH\n" {
		t.Fatalf("auto type python3 = %q", got)
	}
	if got := runDiscovery(t, "type -a python3", "auto").Stdout; got != "python3 is bundled Python (inline/scratch) or PATH\npython3 is "+py3Path+"\n" {
		t.Fatalf("auto type -a python3 = %q", got)
	}
	if got := runDiscovery(t, "type python3", "bundled").Stdout; got != "python3 is bundled Python\n" {
		t.Fatalf("bundled type python3 = %q", got)
	}
	if got := runDiscovery(t, "which python3", "path").Stdout; got != py3Path+"\n" {
		t.Fatalf("path which python3 = %q, want %q", got, py3Path+"\n")
	}

	// With no bundled Python runner attached: auto falls back strictly to PATH.
	f.Runtime.PortablePython = nil
	if got := runDiscovery(t, "command -v python3", "auto").Stdout; got != py3Path+"\n" {
		t.Fatalf("no-bundled auto command -v python3 = %q, want %q", got, py3Path+"\n")
	}
}
