//go:build darwin || linux

package session

import (
	"context"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/confine/confinetest"
	"github.com/lycaon/lycaon/internal/fspath"
	confinefixture "github.com/lycaon/lycaon/internal/testsetup/confine"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools/native/command"
)

func TestLiveDirectoryAndFileCreationRefusalReviewParity(t *testing.T) {
	if testing.Short() {
		t.Skip("applied confinement is slow to set up")
	}
	testutil.RequireConfinement(t, confine.Available())
	python := "/usr/bin/python3"
	if _, err := os.Stat(python); err != nil {
		python, err = exec.LookPath("python3")
		if err != nil {
			t.Skip("python3 is required for syscall creation probe")
		}
	}
	// Warm macOS xcrun shim outside the sandbox.
	_, _ = exec.Command(python, "-c", "pass").CombinedOutput()
	confinefixture.RequireRefusalReports(t)

	self, err := os.Executable()
	testutil.FailErr(t, "os.Executable", err)
	projectDir := fspath.CanonicalPath(t.TempDir())

	account, err := user.LookupId(strconv.Itoa(os.Getuid()))
	testutil.FailErr(t, "lookup user", err)
	outsideDir, err := os.MkdirTemp(account.HomeDir, ".paintedwolf-dir-review-") //nolint:usetesting // Must be outside machine temp.
	testutil.FailErr(t, "create outside dir", err)
	t.Cleanup(func() { _ = os.RemoveAll(outsideDir) })
	outsideDir = fspath.CanonicalPath(outsideDir)

	machineTemp, err := os.MkdirTemp("/tmp", "pw-dir-review-") //nolint:usetesting // Exercise real machine temp.
	testutil.FailErr(t, "create machine temp dir", err)
	t.Cleanup(func() { _ = os.RemoveAll(machineTemp) })
	machineTemp = fspath.CanonicalPath(machineTemp)

	const (
		mkdirScript = "import os, sys\nos.mkdir(sys.argv[1])\n"
		fileScript  = "import os, sys\nfd = os.open(sys.argv[1], os.O_CREAT | os.O_EXCL | os.O_WRONLY, 0o600)\nos.close(fd)\n"
	)

	cases := []struct {
		name      string
		parent    string
		child     string
		script    string
		directory bool
	}{
		{name: "outside_folder", parent: outsideDir, child: "new-folder", script: mkdirScript, directory: true},
		{name: "outside_file", parent: outsideDir, child: "new-file", script: fileScript, directory: false},
		{name: "machine_temp_folder", parent: machineTemp, child: "new-folder", script: mkdirScript, directory: true},
		{name: "machine_temp_file", parent: machineTemp, child: "new-file", script: fileScript, directory: false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			target := filepath.Join(tc.parent, tc.child)
			c := &confine.Confinement{Roots: []string{projectDir}, Network: confine.NetworkDeny}
			lease, err := confine.BindAction(c, confine.EgressCommand{
				SessionID:   "dir-review-parity",
				ToolName:    "command",
				CommandLine: "probe",
			})
			testutil.FailErr(t, "bind action", err)
			cmd, cleanup, err := confinetest.Command(context.Background(), self, python, []string{"-", target}, *c)
			testutil.FailErr(t, "build confined command", err)
			cmd.Stdin = strings.NewReader(tc.script)
			out, runErr := cmd.CombinedOutput()
			cleanup()
			refusals := lease.SettledRefusals(t.Context())
			lease.Close(t.Context())
			if runErr == nil {
				t.Fatalf("refused creation succeeded unexpectedly\noutput: %s", out)
			}

			wantRoot := tc.parent
			if tc.directory {
				wantRoot = target
			}
			matched := false
			for _, r := range refusals.Refusals {
				if r.Operation == "file-write-create" && r.Target == target &&
					r.Recovery == confine.RecoverWriteRoot && r.Grant == wantRoot &&
					r.CreatesDirectory == tc.directory && r.ReviewsDirectoryCreation() == tc.directory {
					matched = true
				}
			}
			if !matched {
				t.Fatalf("expected file-write-create refusal for %s (directory=%v grant=%s): %+v\noutput: %s",
					target, tc.directory, wantRoot, refusals.Refusals, out)
			}

			f := newCapabilityReviewFixture(t, false)
			broker := &WriteRootCheckpointBroker{Checkpoints: f.checkpoints, Runtime: f.checkpoints.write}
			in := command.PathRefusalReview{
				SandboxWriteRootAsk: command.SandboxWriteRootAsk{
					SessionID:  f.context.Identity.SessionID,
					ProjectID:  f.context.Identity.ProjectID,
					ToolCallID: "parity-" + tc.name,
					ProjectDir: projectDir,
					ToolName:   "command",
					Command:    "probe",
				},
				ActionID: "parity-action-" + tc.name,
				Observation: confine.Observation{
					Applied:           true,
					TerminationReason: "exited",
					FailedStages:      []string{"probe"},
					Refusals:          refusals,
				},
			}
			broker.ReviewPathRefusals(t.Context(), in)
			if len(f.checkpoints.requests) != 1 {
				t.Fatalf("emitted reviews = %d, want 1", len(f.checkpoints.requests))
			}
			plan := f.checkpoints.requests[0].ApprovalPlan
			if len(plan.Subject.Targets) != 1 || plan.Subject.Targets[0].Label != wantRoot ||
				(plan.Subject.Targets[0].Details["creates_folder"] == true) != tc.directory {
				t.Fatalf("unexpected review targets = %+v, want label=%s creates_folder=%v",
					plan.Subject.Targets, wantRoot, tc.directory)
			}
			opt, ok := plan.Option(plan.RecommendedOptionID)
			if !ok || len(opt.Authority) != 1 || !slices.Equal(opt.Authority[0].WriteRoots, []string{wantRoot}) {
				t.Fatalf("unexpected proposed write authority: %+v", opt)
			}
			creation := opt.Authority[0].CreateDirectories
			if tc.directory && (len(creation) != 1 || creation[0].Path != target) || !tc.directory && len(creation) != 0 {
				t.Fatalf("unexpected proposed directory creation: %+v", creation)
			}
		})
	}
}
