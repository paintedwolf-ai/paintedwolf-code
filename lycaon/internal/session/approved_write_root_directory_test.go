//go:build darwin || linux

package session

import (
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/confine/admissiontest"
	"github.com/lycaon/lycaon/internal/confine/confinetest"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/gate"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/isolation"
	"github.com/lycaon/lycaon/internal/pathgrant"
	"github.com/lycaon/lycaon/internal/session/approvalstate"
	confinefixture "github.com/lycaon/lycaon/internal/testsetup/confine"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools/native/command"
)

func TestWriteRootApprovalDisclosesNewDirectoryBeforeAnyMutation(t *testing.T) {
	parent, err := filepath.EvalSymlinks(t.TempDir())
	testutil.FailErr(t, "resolve parent", err)
	root := filepath.Join(parent, "new")
	checkpoints := &cannedWriteRootCheckpoints{}
	runtime := approvalstate.NewSandboxPathGrantRuntime()
	broker := &WriteRootCheckpointBroker{
		Checkpoints: checkpoints, Runtime: runtime,
		ApprovalsDisabled: func(string) bool { return true },
		Posture:           func(string) gate.Posture { return gate.PostureLight },
	}
	got, err := broker.Authorize(t.Context(), command.SandboxWriteRootAsk{
		SessionID: "chat", ProjectDir: t.TempDir(), ToolCallID: "call", ToolName: "command",
		ProposedWriteRoot: root, CreateDirectory: true,
	})
	testutil.FailErr(t, "decline directory creation", err)
	if !got.Raised || !got.Denied || got.Authorized || checkpoints.requested == nil {
		t.Fatalf("review outcome = %+v", got)
	}
	plan := checkpoints.requested.ApprovalPlan
	if len(plan.PathSubjects) != 1 || !plan.PathSubjects[0].Folder ||
		len(plan.PathSubjects[0].Create) != 1 || plan.PathSubjects[0].Create[0] != root {
		t.Fatalf("approval concealed the creation: %+v", plan.PathSubjects)
	}
	for _, option := range plan.Options {
		if option.Kind == hitl.ApprovalOptionCurrentAction {
			continue
		}
		for _, authority := range option.Authority {
			if len(authority.CreateDirectories) != 1 || authority.CreateDirectories[0].Path != root {
				t.Fatalf("approval bound a different directory: %+v", authority)
			}
		}
	}
	if _, err := os.Lstat(root); !os.IsNotExist(err) {
		t.Fatalf("declined directory was created: %v", err)
	}
	if got := runtime.SessionWriteRoots("chat", ""); len(got) != 0 {
		t.Fatalf("declined directory received authority: %v", got)
	}
}

// TestI6MkdirThenRedirectRaisesNoSecondCard verifies invariant I6 on the
// harness sequence: `mkdir -p F && echo x > F/f`. Approving F at its first rung
// or at the rung above F for this chat covers the redirect to F/f without
// raising a second card.
func TestI6MkdirThenRedirectRaisesNoSecondCard(t *testing.T) {
	for _, rungIndex := range []int{0, 1} {
		name := "first_rung"
		if rungIndex == 1 {
			name = "parent_rung"
		}
		t.Run(name, func(t *testing.T) {
			parent := pathgrant.Canonical(t.TempDir())
			folderF := filepath.Join(parent, "F")
			fileF := filepath.Join(folderF, "f")

			mkdirSubject, err := pathgrant.FileToolSubject("mkdir", folderF, pathgrant.AccessWrite, nil)
			testutil.FailErr(t, "mkdir subject", err)
			if len(mkdirSubject.Rungs) < 2 || mkdirSubject.Rungs[0] != folderF || mkdirSubject.Rungs[1] != parent {
				t.Fatalf("unexpected rungs for F: %v", mkdirSubject.Rungs)
			}

			runtime := approvalstate.NewSandboxPathGrantRuntime()
			// Approve the chosen rung for this chat.
			approvedRung := mkdirSubject.Rungs[rungIndex]
			runtime.SetPathGrantsSource(func(session, _ string) []pathgrant.Path {
				if session != "chat" {
					return nil
				}
				return []pathgrant.Path{{Path: approvedRung, Access: pathgrant.AccessWrite, Tree: true}}
			}, pathgrant.AccessWrite)

			redirectSubject, err := pathgrant.OutputRedirectSubject(fileF)
			testutil.FailErr(t, "redirect subject", err)

			checkpoints := &cannedWriteRootCheckpoints{}
			broker := &WriteRootCheckpointBroker{
				Checkpoints: checkpoints,
				Runtime:     runtime,
				Posture:     func(string) gate.Posture { return gate.PostureStrict },
			}
			got, err := broker.Authorize(t.Context(), command.SandboxWriteRootAsk{
				SessionID:         "chat",
				ProjectDir:        t.TempDir(),
				ToolCallID:        "call-redirect",
				ToolName:          "command",
				ProposedWriteRoot: redirectSubject.Path,
			})
			testutil.FailErr(t, "authorize redirect after mkdir approval", err)
			if got.Raised || !got.Authorized || checkpoints.requested != nil {
				t.Fatalf("redirect raised a second card or was not authorized: result=%+v requested=%v", got, checkpoints.requested != nil)
			}
		})
	}
}

// TestBroadFolderContainingControlPlaneNoLongerMarkedSensitive verifies D4:
// a folder containing the control-plane config directory is no longer marked
// "broad" or sensitive on the write-root card.
func TestBroadFolderContainingControlPlaneNoLongerMarkedSensitive(t *testing.T) {
	home := pathgrant.Canonical(t.TempDir())
	t.Setenv("HOME", home)
	state := filepath.Join(home, ".config", "paintedwolf-test")
	t.Setenv("LYCAON_CONFIG_DIR", state)
	testutil.FailErr(t, "mkdir state", os.MkdirAll(state, 0o700))

	checkpoints := &cannedWriteRootCheckpoints{}
	runtime := approvalstate.NewSandboxPathGrantRuntime()
	broker := &WriteRootCheckpointBroker{
		Checkpoints: checkpoints,
		Runtime:     runtime,
		Posture:     func(string) gate.Posture { return gate.PostureStrict },
	}
	got, err := broker.Authorize(t.Context(), command.SandboxWriteRootAsk{
		SessionID:         "chat",
		ProjectDir:        t.TempDir(),
		ToolCallID:        "call-home",
		ToolName:          "command",
		ProposedWriteRoot: home,
	})
	testutil.FailErr(t, "authorize home write root", err)
	if !got.Raised || checkpoints.requested == nil {
		t.Fatalf("expected card for home under strict posture, got %+v", got)
	}
	details := checkpoints.requested.ApprovalPlan.Subject.Targets[0].Details
	if _, hasBroadDetail := details["control_plane_within"]; hasBroadDetail {
		t.Fatalf("broad detail control_plane_within should be removed (D4), got %+v", details)
	}
}

// TestWriteRootAndReadPathBrokerRefusePathTooLongBeforeCard verifies D23 for
// declared write_root and read_path requests through WriteRootCheckpointBroker.
func TestWriteRootAndReadPathBrokerRefusePathTooLongBeforeCard(t *testing.T) {
	base := pathgrant.Canonical(t.TempDir())
	longPath := base
	for len(longPath) <= pathgrant.MaxCanonicalPathBytes {
		longPath = filepath.Join(longPath, strings.Repeat("a", 100))
	}

	checkpoints := &cannedWriteRootCheckpoints{}
	broker := &WriteRootCheckpointBroker{
		Checkpoints: checkpoints,
		Runtime:     approvalstate.NewSandboxPathGrantRuntime(),
		ReadRuntime: approvalstate.NewSandboxPathGrantRuntime(),
		Posture:     func(string) gate.Posture { return gate.PostureStrict },
	}

	wRes, err := broker.Authorize(t.Context(), command.SandboxWriteRootAsk{
		SessionID: "chat", ProjectDir: t.TempDir(), ToolCallID: "call-w", ToolName: "command",
		ProposedWriteRoot: longPath,
	})
	testutil.FailErr(t, "Authorize overlong write_root", err)
	if !wRes.Denied || wRes.Authorized || wRes.Raised || wRes.DenialCause != isolation.PathDenialPathTooLong {
		t.Fatalf("overlong write_root = %+v, want Denied with PathDenialPathTooLong", wRes)
	}

	rRes, err := broker.AuthorizeRead(t.Context(), command.SandboxReadPathAsk{
		SessionID: "chat", ProjectDir: t.TempDir(), ToolCallID: "call-r", ToolName: "command",
		ProposedReadPath: longPath,
	})
	testutil.FailErr(t, "AuthorizeRead overlong read_path", err)
	if !rRes.Denied || rRes.Authorized || rRes.Raised || rRes.DenialCause != isolation.PathDenialPathTooLong {
		t.Fatalf("overlong read_path = %+v, want Denied with PathDenialPathTooLong", rRes)
	}
	if checkpoints.requested != nil {
		t.Fatal("overlong path minted a checkpoint")
	}
}

// TestRedirectSubjectCarriesNestedCreationsThroughBroker verifies D7 wiring on
// the redirect -> broker route: `> A/B/f` with A missing binds A, A/B, and f
// (File: true) onto the card's approval authority, and a declined card leaves
// nothing on disk.
func TestRedirectSubjectCarriesNestedCreationsThroughBroker(t *testing.T) {
	base := pathgrant.Canonical(t.TempDir())
	dirA := filepath.Join(base, "A")
	dirB := filepath.Join(dirA, "B")
	fileF := filepath.Join(dirB, "f")

	subject, err := pathgrant.OutputRedirectSubject(fileF)
	testutil.FailErr(t, "OutputRedirectSubject", err)

	checkpoints := &cannedWriteRootCheckpoints{approve: false}
	broker := &WriteRootCheckpointBroker{
		Checkpoints: checkpoints,
		Runtime:     approvalstate.NewSandboxPathGrantRuntime(),
		Posture:     func(string) gate.Posture { return gate.PostureStrict },
	}
	got, err := broker.Authorize(t.Context(), command.SandboxWriteRootAsk{
		SessionID: "chat", ProjectDir: t.TempDir(), ToolCallID: "call-redir", ToolName: "command",
		ProposedWriteRoot: subject.Path, Subject: &subject,
	})
	testutil.FailErr(t, "Authorize redirect", err)
	if !got.Raised || !got.Denied || got.Authorized || checkpoints.requested == nil {
		t.Fatalf("declined redirect = %+v", got)
	}
	plan := checkpoints.requested.ApprovalPlan
	rec, ok := plan.Option(plan.RecommendedOptionID)
	if !ok || len(rec.Authority) != 1 || rec.Authority[0].Kind != hitl.AuthorityGrant {
		t.Fatalf("missing generic_grant option on redirect plan: %+v", plan)
	}
	creations := rec.Authority[0].CreateDirectories
	if len(creations) != 3 || creations[0].Path != dirA || creations[0].File ||
		creations[1].Path != dirB || creations[1].File ||
		creations[2].Path != fileF || !creations[2].File {
		t.Fatalf("redirect creations = %+v, want [A, A/B, A/B/f(file)]", creations)
	}
	if _, err := os.Lstat(dirA); !os.IsNotExist(err) {
		t.Fatalf("declined redirect created %s: %v", dirA, err)
	}
}

type syntheticPathFileInfo struct {
	sys any
}

func (syntheticPathFileInfo) Name() string       { return "workspace" }
func (syntheticPathFileInfo) Size() int64        { return 0 }
func (syntheticPathFileInfo) Mode() fs.FileMode  { return fs.ModeDir | 0o755 }
func (syntheticPathFileInfo) ModTime() time.Time { return time.Time{} }
func (syntheticPathFileInfo) IsDir() bool        { return true }
func (f syntheticPathFileInfo) Sys() any         { return f.sys }

func TestCapturePathIdentityPreservesDeviceID(t *testing.T) {
	var st syscall.Stat_t
	switch dev := any(&st.Dev).(type) {
	case *int32:
		if runtime.GOOS != "darwin" {
			t.Fatalf("expected *int32 Stat_t.Dev only on darwin, got %s", runtime.GOOS)
		}
		cases := []struct {
			in   int32
			want uint64
		}{
			{0, 0},
			{1, 1},
			{0x01000004, 0x01000004},
			{math.MaxInt32, 0x000000007fffffff},
			{-1, 0xffffffffffffffff},
			{math.MinInt32, 0xffffffff80000000},
		}
		for _, tc := range cases {
			*dev = tc.in
			id, ok := capturePathIdentity(syntheticPathFileInfo{sys: &st})
			if !ok || id.Dev != tc.want {
				t.Fatalf("capturePathIdentity(Dev=%d) = (%#x, %v), want (%#x, true)", tc.in, id.Dev, ok, tc.want)
			}
		}
	case *uint64:
		if runtime.GOOS != "linux" {
			t.Fatalf("expected *uint64 Stat_t.Dev only on linux, got %s", runtime.GOOS)
		}
		for _, want := range []uint64{0, 1, 0x01000004, math.MaxUint64} {
			*dev = want
			id, ok := capturePathIdentity(syntheticPathFileInfo{sys: &st})
			if !ok || id.Dev != want {
				t.Fatalf("capturePathIdentity(Dev=%#x) = (%#x, %v), want (%#x, true)", want, id.Dev, ok, want)
			}
		}
	default:
		t.Fatalf("unexpected syscall.Stat_t.Dev type %T on %s", dev, runtime.GOOS)
	}
}

func runConfinedPolicyFolderCommand(
	t *testing.T,
	testBin string,
	f *capabilityReviewFixture,
	broker *WriteRootCheckpointBroker,
	extraAccess []pathgrant.Path,
	bin string,
	args []string,
) ([]byte, confine.SandboxRefusals, confine.Observation, error) {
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
	return out, refusals, stamped.Observation, runErr
}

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
		out, refusals, obs, runErr := runConfinedPolicyFolderCommand(t, testBin, f, broker, nil, "/bin/mv", []string{pwDir, movedDir})
		if runErr == nil {
			t.Fatalf("first mv %s -> %s succeeded unexpectedly: %s", pwDir, movedDir, out)
		}
		if _, err := os.Lstat(approvals); err != nil {
			t.Fatalf("approvals.yaml missing after refused move: %v", err)
		}
		writeRefusals := refusals.With(confine.RecoverWriteRoot)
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
		if !res.Authorized || len(f.checkpoints.requests) != 1 {
			t.Fatalf("authorized=%v total approval cards=%d, want true and 1", res.Authorized, len(f.checkpoints.requests))
		}

		var extra []pathgrant.Path
		if res.Access != nil {
			extra = append(extra, *res.Access)
		}

		// Second start: moving the approved folder succeeds.
		out, _, _, runErr = runConfinedPolicyFolderCommand(t, testBin, f, broker, extra, "/bin/mv", []string{pwDir, movedDir})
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
		out, _, _, runErr = runConfinedPolicyFolderCommand(t, testBin, f, broker, extra, "/bin/mv", []string{stagedDir, pwDir})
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
		broker := &WriteRootCheckpointBroker{Checkpoints: f.checkpoints, Runtime: f.checkpoints.write, ReadRuntime: f.checkpoints.read, Authority: f.checkpoints.authority}
		projectDir := fspath.CanonicalPath(f.context.ActiveRootPath())
		agentsDir := filepath.Join(projectDir, ".agents")
		movedDir := filepath.Join(projectDir, "old-agents")
		testutil.FailErr(t, "mkdir .agents", os.MkdirAll(agentsDir, 0o755))
		testutil.FailErr(t, "write ordinary note", os.WriteFile(filepath.Join(agentsDir, "notes.txt"), []byte("plain note\n"), 0o600))

		out, refusals, _, runErr := runConfinedPolicyFolderCommand(t, testBin, f, broker, nil, "/bin/mv", []string{agentsDir, movedDir})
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
		broker := &WriteRootCheckpointBroker{Checkpoints: f.checkpoints, Runtime: f.checkpoints.write, ReadRuntime: f.checkpoints.read, Authority: f.checkpoints.authority}
		projectDir := fspath.CanonicalPath(f.context.ActiveRootPath())
		pwDir := filepath.Join(projectDir, ".paintedwolf")
		testutil.FailErr(t, "mkdir empty .paintedwolf", os.MkdirAll(pwDir, 0o755))

		out, refusals, _, runErr := runConfinedPolicyFolderCommand(t, testBin, f, broker, nil, "/bin/rmdir", []string{pwDir})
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

func TestPolicyFolderRefusalReviewAndExactCoveringGrant(t *testing.T) {
	t.Parallel()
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
	testutil.FailErr(t, "mkdir .paintedwolf", os.MkdirAll(pwDir, 0o755))
	testutil.FailErr(t, "write approvals.yaml", os.WriteFile(approvals, []byte("rules: []\n"), 0o600))

	if got := reviewedRefusalPath(confine.SandboxRefusal{Target: pwDir, Layer: confine.FloorAgentPolicy}, projectDir); got != pwDir {
		t.Fatalf("reviewedRefusalPath(populated folder) = %q, want %q", got, pwDir)
	}
	if got := reviewedRefusalPath(confine.SandboxRefusal{Target: approvals, Layer: confine.FloorAgentPolicy}, projectDir); got != "" {
		t.Fatalf("reviewedRefusalPath(policy file) = %q, want empty", got)
	}

	// A wider project-root grant never covers a populated policy folder.
	if covering, ok := broker.coveringWriteGrant(f.context.Identity.SessionID, f.context.Identity.ProjectID, pwDir, confine.WriteSubjectOrdinary, true, []string{projectDir}); ok {
		t.Fatalf("wider project root covered policy folder: %q", covering)
	}
	// An exact chat root covers the policy folder.
	if covering, ok := broker.coveringWriteGrant(f.context.Identity.SessionID, f.context.Identity.ProjectID, pwDir, confine.WriteSubjectOrdinary, true, []string{pwDir}); !ok || !confine.PathEqual(covering, pwDir) {
		t.Fatalf("exact chat root did not cover policy folder: (%q, %v)", covering, ok)
	}

	// Authorizing asks once, installs the exact grant, and a second call reuses it.
	ask := command.SandboxWriteRootAsk{
		SessionID:         f.context.Identity.SessionID,
		ProjectID:         f.context.Identity.ProjectID,
		ToolCallID:        "policy-folder-unit",
		ProjectDir:        projectDir,
		ToolName:          "command",
		Command:           "mv .paintedwolf old-pw",
		ProposedWriteRoot: pwDir,
	}
	res, err := broker.Authorize(t.Context(), ask)
	testutil.FailErr(t, "first authorize", err)
	if !res.Authorized || len(f.checkpoints.requests) != 1 {
		t.Fatalf("first authorize = (%+v, cards=%d), want authorized with 1 card", res, len(f.checkpoints.requests))
	}
	res2, err := broker.Authorize(t.Context(), ask)
	testutil.FailErr(t, "second authorize", err)
	if !res2.Authorized || len(f.checkpoints.requests) != 1 {
		t.Fatalf("second authorize = (%+v, cards=%d), want reused grant with 1 total card", res2, len(f.checkpoints.requests))
	}
}
