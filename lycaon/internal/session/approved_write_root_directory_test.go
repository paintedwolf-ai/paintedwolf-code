//go:build darwin || linux

package session

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/gate"
	"github.com/lycaon/lycaon/internal/pathgrant"
	"github.com/lycaon/lycaon/internal/session/approvalstate"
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
	if len(plan.Subject.Targets) != 1 || plan.Subject.Targets[0].Details["creates_folder"] != true {
		t.Fatalf("approval concealed the creation: %+v", plan.Subject.Targets)
	}
	for _, option := range plan.Options {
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

			mkdirSubject, err := pathgrant.FileToolSubject(folderF, pathgrant.AccessWrite, true)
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
