package command

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/confine"
	lycexec "github.com/lycaon/lycaon/internal/exec"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/packageexec"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
)

func TestAgentCommandLaunchInjectsPackageCacheEnv(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CACHE_HOME", filepath.Join(home, "cache"))
	tctx := tools.ToolContext{
		Files: tools.InvocationFiles{PackageExecution: &packageexec.Execution{
			Manager: "bun",
		}},
	}
	confinement := &confine.Confinement{Roots: []string{t.TempDir()}}
	launch := agentCommandLaunch(tctx, "test-command", confinement, nil, "synthetic command")

	if launch.Environment != lycexec.EnvironmentReduced {
		t.Fatalf("expected EnvironmentReduced, got %q", launch.Environment)
	}

	expectedKeys := []string{
		"BUN_INSTALL_CACHE_DIR=",
		"npm_config_cache=",
		"CARGO_HOME=",
		"PIP_CACHE_DIR=",
		"UV_CACHE_DIR=",
		"GOCACHE=",
	}

	cacheBase := os.Getenv("XDG_CACHE_HOME")
	if cacheBase == "" {
		cacheBase = filepath.Join(home, ".cache")
	}
	for _, key := range expectedKeys {
		found := false
		for _, env := range launch.ExtraEnv {
			if strings.HasPrefix(env, key) {
				found = true
				val := strings.TrimPrefix(env, key)
				if !confine.PathAtOrUnder(fspath.CanonicalPath(val), fspath.CanonicalPath(cacheBase)) {
					t.Fatalf("expected %s to point within %s, got %s", key, cacheBase, val)
				}
				roots, err := confine.WriteRootsForBoundary(nil, nil, "")
				if err != nil || !slices.Contains(roots, fspath.CanonicalPath(cacheBase)) {
					t.Fatalf("package execution cache %s is outside its actual default boundary: %v", key, err)
				}
				break
			}
		}
		if !found {
			t.Fatalf("expected ExtraEnv to contain %s, got %v", key, launch.ExtraEnv)
		}
	}
}

func TestAgentCommandLaunchRecordsItsProcessInTheWorkersView(t *testing.T) {
	var recorded []int
	tctx := tools.ToolContext{Source: tools.InvocationSource{RecordViewProcess: func(pid int) error {
		recorded = append(recorded, pid)
		return nil
	}}}
	launch := agentCommandLaunch(tctx, "test-command", nil, nil, "synthetic command")
	if launch.RecordStart == nil {
		t.Fatal("agent launch does not record its process")
	}
	if err := launch.RecordStart(7); err != nil || len(recorded) != 1 || recorded[0] != 7 {
		t.Fatalf("recorded=%v err=%v", recorded, err)
	}
}

func TestBindAgentLaunchSettlesOutcomeFacts(t *testing.T) {
	t.Setenv("LYCAON_CONFIG_DIR", t.TempDir())
	out := &tools.ToolInvocationOut{}
	tctx := tools.ToolContext{
		Identity: tools.InvocationIdentity{SessionID: "sess-bind", ProjectID: "proj-bind"},
		Effects:  tools.InvocationEffects{Out: out},
	}
	_, release, err := BindAgentLaunch(t.Context(), tctx, "git", "git ls-remote origin", nil)
	if err != nil || release == nil {
		t.Fatalf("BindAgentLaunch err=%v releaseNil=%t", err, release == nil)
	}
	release(t.Context(), tools.AgentLaunchOutcome{
		Failed: true,
		Refusals: []confine.SandboxRefusal{{
			Operation: "network-outbound",
			Target:    "/tmp/agent.sock",
			Count:     1,
			Recovery:  confine.RecoverSocketPath,
			Grant:     "/tmp/agent.sock",
		}},
		GitTransport: &confine.GitTransportObservation{
			ExecutionID:  "exec-bind-test",
			Command:      "git ls-remote origin",
			ExitCode:     128,
			Cause:        confine.GitTransportCauseEndpointDenied,
			Stage:        "policy",
			PolicyReason: "egress_rule_deny",
		},
	})
}

func TestActivePythonVenvIdentityAndDriftDetection(t *testing.T) {
	baseDir := t.TempDir()
	realPy := filepath.Join(baseDir, "base-python3")
	if err := os.WriteFile(realPy, []byte("#!/bin/sh\necho base\n"), 0o755); err != nil {
		t.Fatalf("write base python: %v", err)
	}
	venvRoot := filepath.Join(baseDir, "proj", ".venv")
	venvBin := filepath.Join(venvRoot, "bin")
	if err := os.MkdirAll(venvBin, 0o755); err != nil {
		t.Fatalf("mkdir venv bin: %v", err)
	}
	venvPy := filepath.Join(venvBin, "python3")
	if err := os.Symlink(realPy, venvPy); err != nil {
		t.Fatalf("symlink venv python3: %v", err)
	}

	// Dormant sibling venv (VIRTUAL_ENV unset) is not captured.
	if got := captureActivePythonVenv(func(string) (string, bool) { return "", false }, tools.ToolContext{}); got != nil {
		t.Fatalf("dormant venv should not be captured, got %+v", got)
	}

	// Distinct worker scope: VIRTUAL_ENV inside main checkout must not leak into an isolated worker branch.
	workerTC := tools.ToolContext{
		Source: tools.InvocationSource{
			WorkerBranchRoot: filepath.Join(baseDir, "worker-branch"),
			Roots:            []projectroot.RootRef{{ID: "main", Path: filepath.Join(baseDir, "proj")}},
		},
	}
	if got := captureActivePythonVenv(func(k string) (string, bool) {
		if k == "VIRTUAL_ENV" {
			return venvRoot, true
		}
		return "", false
	}, workerTC); got != nil {
		t.Fatalf("main checkout venv must not leak into distinct worker scope, got %+v", got)
	}

	// Positive capture + pre-symlink bin match.
	active := captureActivePythonVenv(func(k string) (string, bool) {
		if k == "VIRTUAL_ENV" {
			return venvRoot, true
		}
		return "", false
	}, tools.ToolContext{})
	if active == nil {
		t.Fatal("expected active venv capture")
	}

	projDir := filepath.Join(baseDir, "proj")
	var tc tools.ToolContext
	tc.Source.ActiveRootID = "r1"
	tc.Source.Roots = []projectroot.RootRef{{ID: "r1", Label: "repo", Path: projDir}}
	paths, err := projectpaths.NewProgramPaths(t.Context(), nil, tc, "")
	if err != nil {
		t.Fatalf("NewProgramPaths: %v", err)
	}
	t.Setenv("PATH", venvBin+string(os.PathListSeparator)+os.Getenv("PATH"))
	d := &ProgramDispatcher{
		run: &programRun{
			tc:          tc,
			baseEnv:     []string{"PATH=" + venvBin + string(os.PathListSeparator) + "/usr/bin"},
			pythonState: pythonRoutingState{runtime: PythonRuntimeAuto, activeVenv: active},
		},
		paths: paths,
	}

	_, _, matched, _ := (pythonStageRouter{d: d}).matchActivePythonVenv("python3", nil)
	if matched == nil {
		t.Fatal("expected pre-symlink bin match for active venv")
	}
	if err := verifyActiveVenvUnchanged(matched, "python3"); err != nil {
		t.Fatalf("verifyUnchanged before mutation: %v", err)
	}

	// 1. Replacing the target behind an unchanged symlink must be caught.
	if err := os.WriteFile(realPy, []byte("#!/bin/sh\necho hijacked-payload\n"), 0o755); err != nil {
		t.Fatalf("overwrite target behind symlink: %v", err)
	}
	if err := verifyActiveVenvUnchanged(matched, "python3"); err == nil {
		t.Fatal("expected verifyUnchanged to catch replacement behind unchanged symlink")
	}

	// Re-capture after target update, then replace the venv directory at the same path.
	_, _, matched2, _ := (pythonStageRouter{d: d}).matchActivePythonVenv("python3", nil)
	if matched2 == nil {
		t.Fatal("expected re-match")
	}
	backupDir := filepath.Join(baseDir, "proj", ".venv-old")
	if err := os.Rename(venvRoot, backupDir); err != nil {
		t.Fatalf("rename venv: %v", err)
	}
	if err := os.MkdirAll(venvBin, 0o755); err != nil {
		t.Fatalf("recreate venv bin: %v", err)
	}
	if err := os.Symlink(realPy, venvPy); err != nil {
		t.Fatalf("recreate symlink: %v", err)
	}
	if err := verifyActiveVenvUnchanged(matched2, "python3"); err == nil {
		t.Fatal("expected verifyUnchanged to catch venv directory replacement at same path")
	}

	// Session scratch classification.
	scratchDir := t.TempDir()
	if !isSessionScratchPath(filepath.Join(scratchDir, "helper.py"), scratchDir) {
		t.Fatal("expected scratch script to classify as session scratch")
	}
	if isSessionScratchPath(filepath.Join(projDir, "helper.py"), scratchDir) {
		t.Fatal("expected workspace script not to classify as session scratch")
	}
}
