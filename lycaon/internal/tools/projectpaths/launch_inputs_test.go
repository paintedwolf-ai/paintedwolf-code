//go:build darwin || linux

package projectpaths_test

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/confine"
	hostexec "github.com/lycaon/lycaon/internal/exec"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolprofiles"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
)

func TestActualLaunchUsesCheckedProgramPathHandles(t *testing.T) {
	tc, root := readSessionContext(t)
	echo, err := filepath.EvalSymlinks("/bin/echo")
	testutil.FailErr(t, "resolve echo executable", err)
	// This fixture explicitly attaches the native executable directory for reads.
	// Path conversion alone provides neither this read scope nor launch authority.
	tc.Source.Roots = append(tc.Source.Roots, projectroot.RootRef{ID: "native-fixture", Label: "native-fixture", Path: filepath.Dir(echo)})
	paths, err := projectpaths.NewProgramPaths(t.Context(), nil, tc, "pkg")
	if err != nil {
		testutil.FailErr(t, "bind exact program path authority", err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	plan := hostexec.AgentLaunch(hostexec.LaunchAgentCommand, "synthetic checked path launch", &confine.Confinement{Roots: []string{root}, Network: confine.NetworkDeny}).WithPathAuthority(paths)
	cmd, cleanup, err := hostexec.PrepareCommand(ctx, echo, []string{"literal argument"}, hostexec.ExecOpts{Launch: plan, Env: []string{"PATH=/usr/bin:/bin"}})
	if err != nil {
		testutil.FailErr(t, "prepare checked path launch", err)
	}
	defer cleanup()
	var output bytes.Buffer
	cmd.Stdout = &output
	if err := hostexec.RunInOwnGroup(t.Context(), cmd); err != nil {
		testutil.FailErr(t, "hostexec.RunInOwnGroup failed", err)
	}
	if output.String() != "literal argument\n" {
		t.Fatalf("actual output %q", output.String())
	}
}

func TestLaunchInputRefusesLinkOutsideAttachedRoot(t *testing.T) {
	tc, root := readSessionContext(t)
	target := filepath.Join(t.TempDir(), "target")
	testutil.FailErr(t, "seed executable", os.WriteFile(target, []byte("#!/bin/sh\nexit 0\n"), 0o700))
	testutil.FailErr(t, "link to external executable", os.Symlink(target, filepath.Join(root, "link")))
	paths, err := projectpaths.NewProgramPaths(t.Context(), nil, tc, "")
	testutil.FailErr(t, "bind project", err)
	file, err := paths.OpenExecutable(t.Context(), "link")
	if file != nil {
		_ = file.Close()
		t.Fatal("launch input opened an executable outside the attached root")
	}
	reject := toolrejection.AsToolReject(err)
	if reject == nil || reject.Code != policycode.SurveyPathEscape {
		t.Fatalf("launch input error = %v, want SURVEY_PATH_ESCAPE", err)
	}
}

func TestLaunchInputsPreserveActualTargetReadRefusal(t *testing.T) {
	tc, root := readSessionContext(t)
	if err := os.Symlink("../a.go", filepath.Join(root, "pkg", "alias")); err != nil {
		testutil.FailErr(t, "create symlink-refusal fixture", err)
	}
	boundary := sandbox.NewBoundary(sandbox.Config{ProjectRootRequired: true, RejectSymlinkEscape: true}, []sandbox.ToolProfile{{ID: toolprofiles.DefaultToolProfileID, Tools: map[string]bool{"read": true}, ReadGlobs: []string{"pkg", "pkg/**"}}})
	paths, err := projectpaths.NewProgramPaths(t.Context(), boundary, tc, "pkg")
	if err != nil {
		testutil.FailErr(t, "bind restricted read path authority", err)
	}
	if file, err := paths.OpenExecutable(t.Context(), "alias"); err == nil {
		file.Close()
		t.Fatal("launch input bypassed actual target read authority")
	}
	if file, err := paths.OpenExecutable(t.Context(), "/dev/null"); err == nil {
		file.Close()
		t.Fatal("null device became executable input")
	}
}
