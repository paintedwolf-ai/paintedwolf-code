package session

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/confine/admissiontest"
	"github.com/lycaon/lycaon/internal/confine/confinetest"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/pathgrant"
	confinefixture "github.com/lycaon/lycaon/internal/testsetup/confine"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools/native/command"
)

func TestConfinedPolicyFolderMoveRefusalApprovalAndRetry(t *testing.T) {
	if testing.Short() {
		t.Skip("live confinement fixture requires -short=false")
	}
	switch runtime.GOOS {
	case "darwin":
	case "linux":
		caps, _ := confine.LinuxCapabilities()
		if !caps.Available() {
			t.Fatalf("linux confinement unavailable: %+v", caps)
		}
	default:
		t.Skip("darwin or linux sandbox required")
	}
	confinefixture.RequireRefusalReports(t)
	admissiontest.Enable(t)

	testBin, err := os.Executable()
	testutil.FailErr(t, "locate test executable", err)

	runConfined := func(t *testing.T, f *capabilityReviewFixture, broker *WriteRootCheckpointBroker, extraAccess []pathgrant.Path, bin string, args []string) (error, []byte, confine.SandboxRefusals, confine.Observation) {
		t.Helper()
		projectDir := fspath.CanonicalPath(f.context.ActiveRootPath())
		req := hitl.ActionConfineRequest(hitl.ActionConfineInputs{
			ProjectID:         f.context.Identity.ProjectID,
			Roots:             []string{projectDir},
			OverlayWriteRoots: broker.SessionWriteRootsForProject(t.Context(), f.context.Identity.SessionID, "", f.context.Identity.ProjectID),
			PathGrants:        append(broker.gatePathGrants(f.context.Identity.SessionID, f.context.Identity.ProjectID), extraAccess...),
		})
		c, ok := confine.DefaultConfinement(req)
		if !ok || c == nil {
			t.Fatalf("default confinement unavailable for %s", projectDir)
		}
		c.Network = confine.NetworkDeny
		lease, err := confine.BindAction(c, confine.EgressCommand{
			SessionID:   f.context.Identity.SessionID,
			ProjectID:   f.context.Identity.ProjectID,
			ToolName:    "command",
			CommandLine: bin,
		})
		testutil.FailErr(t, "bind action", err)
		cmd, cleanup, err := confinetest.Command(t.Context(), testBin, bin, args, *c)
		testutil.FailErr(t, "build confined command", err)
		out, runErr := cmd.CombinedOutput()
		cleanup()
		refusals := lease.SettledRefusals(t.Context())
		lease.Close(t.Context())
		stamped := confine.StampRefusal("command", f.context.Identity.SessionID, confine.BoundaryOf(c), confine.RefusalContext{
			TerminationReason: "exited",
			Refusals:          refusals,
		})
		if runErr != nil {
			stamped.Observation.FailedStages = []string{bin}
		}
		return runErr, out, refusals, stamped.Observation
	}

	t.Run("populated_folder_refused_asked_once_then_moved", func(t *testing.T) {
		f := newCapabilityReviewFixture(t, true)
		broker := &WriteRootCheckpointBroker{
			Checkpoints: f.checkpoints,
			Runtime:     f.checkpoints.write,
			ReadRuntime: f.checkpoints.read,
			Authority:   f.checkpoints.authority,
		}
		projectDir := fspath.CanonicalPath(f.context.ActiveRootPath())
		pwDir := filepath.Join(projectDir, ".paintedwolf")
		approvals := filepath.Join(pwDir, "approvals.yaml")
		movedDir := filepath.Join(projectDir, "old-pw")
		stagedDir := filepath.Join(projectDir, "staged")
		testutil.FailErr(t, "mkdir .paintedwolf", os.MkdirAll(pwDir, 0o755))
		testutil.FailErr(t, "write approvals.yaml", os.WriteFile(approvals, []byte("rules: []\n"), 0o600))
		testutil.FailErr(t, "mkdir staged", os.MkdirAll(stagedDir, 0o755))
		testutil.FailErr(t, "write staged approvals.yaml", os.WriteFile(filepath.Join(stagedDir, "approvals.yaml"), []byte("rules: []\n"), 0o600))

		// First start: moving a folder holding a protected file is refused.
		runErr, out, refusals, obs := runConfined(t, f, broker, nil, "/bin/mv", []string{pwDir, movedDir})
		if runErr == nil {
			t.Fatalf("first mv %s -> %s succeeded unexpectedly: %s", pwDir, movedDir, out)
		}
		if _, err := os.Lstat(approvals); err != nil {
			t.Fatalf("approvals.yaml missing after refused move: %v", err)
		}
		writeRefusals := refusals.With(confine.RecoverWriteRoot)
		if len(writeRefusals) == 0 {
			t.Fatalf("expected write_root refusal for %s, got %+v", pwDir, refusals)
		}
		var grant string
		for _, r := range writeRefusals {
			if confine.PathEqual(r.Grant, pwDir) {
				grant = r.Grant
				break
			}
		}
		if grant == "" {
			t.Fatalf("expected write_root grant %s, got %+v", pwDir, writeRefusals)
		}

		// Post-refusal review raises one card for the refused folder and approves it.
		broker.ReviewPathRefusals(t.Context(), command.PathRefusalReview{
			SandboxWriteRootAsk: command.SandboxWriteRootAsk{
				SessionID:  f.context.Identity.SessionID,
				ProjectID:  f.context.Identity.ProjectID,
				ToolCallID: "move-pw-refusal",
				ProjectDir: projectDir,
				ToolName:   "command",
				Command:    "mv .paintedwolf old-pw",
			},
			ActionID:    "move-pw-action",
			Observation: obs,
		})
		if len(f.checkpoints.requests) != 1 {
			t.Fatalf("post-refusal review raised %d approval cards, want 1", len(f.checkpoints.requests))
		}

		// Retrying with the refusal's named write_root reuses that single approval without asking again.
		res, err := broker.Authorize(t.Context(), command.SandboxWriteRootAsk{
			SessionID:         f.context.Identity.SessionID,
			ProjectID:         f.context.Identity.ProjectID,
			ToolCallID:        "move-pw-retry",
			ProjectDir:        projectDir,
			ToolName:          "command",
			Command:           "mv .paintedwolf old-pw",
			ProposedWriteRoot: grant,
		})
		testutil.FailErr(t, "authorize policy folder write_root", err)
		if !res.Authorized {
			t.Fatalf("policy folder write_root was not authorized: %+v", res)
		}
		if len(f.checkpoints.requests) != 1 {
			t.Fatalf("total approval cards = %d, want 1", len(f.checkpoints.requests))
		}

		var extra []pathgrant.Path
		if res.Access != nil {
			extra = append(extra, *res.Access)
		}

		// Second start: moving the approved folder succeeds.
		runErr, out, _, _ = runConfined(t, f, broker, extra, "/bin/mv", []string{pwDir, movedDir})
		if runErr != nil {
			t.Fatalf("approved mv %s -> %s failed: %v (output=%q)", pwDir, movedDir, runErr, out)
		}
		if _, err := os.Lstat(filepath.Join(movedDir, "approvals.yaml")); err != nil {
			t.Fatalf("moved approvals.yaml missing: %v", err)
		}
		if _, err := os.Lstat(pwDir); !os.IsNotExist(err) {
			t.Fatalf("source %s still exists after move: %v", pwDir, err)
		}

		// The hold on what may newly take the vacated name stays in place.
		runErr, out, _, _ = runConfined(t, f, broker, extra, "/bin/mv", []string{stagedDir, pwDir})
		if runErr == nil {
			t.Fatalf("replacing vacated %s succeeded unexpectedly: %s", pwDir, out)
		}
		if _, err := os.Lstat(filepath.Join(pwDir, "approvals.yaml")); !os.IsNotExist(err) {
			t.Fatalf("staged approvals.yaml landed at vacated %s despite hold: %v", pwDir, err)
		}
		if _, err := os.Lstat(filepath.Join(stagedDir, "approvals.yaml")); err != nil {
			t.Fatalf("staged approvals.yaml missing after refused move: %v", err)
		}
	})

	t.Run("unpopulated_agents_folder_moves_without_question", func(t *testing.T) {
		f := newCapabilityReviewFixture(t, false)
		broker := &WriteRootCheckpointBroker{
			Checkpoints: f.checkpoints,
			Runtime:     f.checkpoints.write,
			ReadRuntime: f.checkpoints.read,
			Authority:   f.checkpoints.authority,
		}
		projectDir := fspath.CanonicalPath(f.context.ActiveRootPath())
		agentsDir := filepath.Join(projectDir, ".agents")
		note := filepath.Join(agentsDir, "notes.txt")
		movedDir := filepath.Join(projectDir, "old-agents")
		testutil.FailErr(t, "mkdir .agents", os.MkdirAll(agentsDir, 0o755))
		testutil.FailErr(t, "write ordinary note", os.WriteFile(note, []byte("plain note\n"), 0o600))

		runErr, out, refusals, _ := runConfined(t, f, broker, nil, "/bin/mv", []string{agentsDir, movedDir})
		if runErr != nil {
			t.Fatalf("mv unpopulated .agents failed: %v (output=%q refusals=%+v)", runErr, out, refusals)
		}
		if _, err := os.Lstat(filepath.Join(movedDir, "notes.txt")); err != nil {
			t.Fatalf("moved note missing: %v", err)
		}
		if len(f.checkpoints.requests) != 0 {
			t.Fatalf("unpopulated .agents move raised %d approval cards, want 0", len(f.checkpoints.requests))
		}
	})

	t.Run("empty_paintedwolf_folder_removed_without_question", func(t *testing.T) {
		f := newCapabilityReviewFixture(t, false)
		broker := &WriteRootCheckpointBroker{
			Checkpoints: f.checkpoints,
			Runtime:     f.checkpoints.write,
			ReadRuntime: f.checkpoints.read,
			Authority:   f.checkpoints.authority,
		}
		projectDir := fspath.CanonicalPath(f.context.ActiveRootPath())
		pwDir := filepath.Join(projectDir, ".paintedwolf")
		testutil.FailErr(t, "mkdir empty .paintedwolf", os.MkdirAll(pwDir, 0o755))

		runErr, out, refusals, _ := runConfined(t, f, broker, nil, "/bin/rmdir", []string{pwDir})
		if runErr != nil {
			t.Fatalf("rmdir empty .paintedwolf failed: %v (output=%q refusals=%+v)", runErr, out, refusals)
		}
		if _, err := os.Lstat(pwDir); !os.IsNotExist(err) {
			t.Fatalf("empty .paintedwolf still exists after rmdir: %v", err)
		}
		if len(f.checkpoints.requests) != 0 {
			t.Fatalf("empty .paintedwolf rmdir raised %d approval cards, want 0", len(f.checkpoints.requests))
		}
	})
}
