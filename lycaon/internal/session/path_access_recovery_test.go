//go:build darwin || linux

package session

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/gate"
	"github.com/lycaon/lycaon/internal/pathgrant"
	"github.com/lycaon/lycaon/internal/session/approvalstate"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools/native/command"
)

func TestPostCommandCheckpointSkipsInaccessibleAncestorUpFront(t *testing.T) {
	base, err := filepath.EvalSymlinks(t.TempDir())
	testutil.FailErr(t, "resolve base", err)
	locked := filepath.Join(base, "inaccessible-ancestor")
	parent := filepath.Join(locked, "TemporaryItems")
	testutil.FailErr(t, "mkdir parent", os.MkdirAll(parent, 0o700))
	leaf := filepath.Join(parent, "xcode-temp-dir")

	// Lock the ancestor so offer-time eligibility establishes it is inaccessible.
	testutil.FailErr(t, "chmod locked 0000", os.Chmod(locked, 0o000))
	t.Cleanup(func() { _ = os.Chmod(locked, 0o700) })

	checkpoints := &cannedWriteRootCheckpoints{}
	runtime := approvalstate.NewSandboxPathGrantRuntime()
	broker := &WriteRootCheckpointBroker{
		Checkpoints: checkpoints,
		Runtime:     runtime,
		Posture:     func(string) gate.Posture { return gate.PostureStrict },
	}

	broker.ReviewPathRefusals(t.Context(), command.PathRefusalReview{
		SandboxWriteRootAsk: command.SandboxWriteRootAsk{
			SessionID:  "chat-1",
			ProjectDir: t.TempDir(),
			ToolCallID: "call-inaccessible",
			ToolName:   "command",
			Command:    "xcodebuild",
		},
		ActionID: "action-1",
		Observation: confine.Observation{
			Applied:      true,
			FailedStages: []string{"xcodebuild"},
			Refusals: confine.SandboxRefusals{
				Witness: confine.WitnessKernel,
				Refusals: []confine.SandboxRefusal{
					{
						Operation: "file-write-create",
						Target:    leaf,
						Layer:     confine.FloorOutsideWriteRoots,
						Recovery:  confine.RecoverWriteRoot,
					},
				},
			},
		},
	})

	if checkpoints.requested != nil {
		t.Fatalf("inaccessible ancestor unexpectedly raised a post-command checkpoint: %+v", checkpoints.requested.ApprovalPlan)
	}
}

func TestPostCommandCheckpointBindsIdentitiesAndAllowsExplicitValidAncestorSelection(t *testing.T) {
	base, err := filepath.EvalSymlinks(t.TempDir())
	testutil.FailErr(t, "resolve base", err)
	execOnly := filepath.Join(base, "var-folders-exec-only")
	tempParent := filepath.Join(execOnly, "TemporaryItems")
	testutil.FailErr(t, "mkdir tempParent", os.MkdirAll(tempParent, 0o700))
	leaf := filepath.Join(tempParent, "xcode-temp-dir")

	// Execute-only ancestor (0111) mirrors macOS /private/var/folders/... behavior.
	testutil.FailErr(t, "chmod execOnly 0111", os.Chmod(execOnly, 0o111))
	t.Cleanup(func() { _ = os.Chmod(execOnly, 0o700) })

	checkpoints := &cannedWriteRootCheckpoints{}
	runtime := approvalstate.NewSandboxPathGrantRuntime()
	broker := &WriteRootCheckpointBroker{
		Checkpoints: checkpoints,
		Runtime:     runtime,
		Posture:     func(string) gate.Posture { return gate.PostureStrict },
	}

	broker.ReviewPathRefusals(t.Context(), command.PathRefusalReview{
		SandboxWriteRootAsk: command.SandboxWriteRootAsk{
			SessionID:  "chat-2",
			ProjectDir: t.TempDir(),
			ToolCallID: "call-exec-only",
			ToolName:   "command",
			Command:    "xcodebuild",
		},
		ActionID: "action-2",
		Observation: confine.Observation{
			Applied:      true,
			FailedStages: []string{"xcodebuild"},
			Refusals: confine.SandboxRefusals{
				Witness: confine.WitnessKernel,
				Refusals: []confine.SandboxRefusal{
					{
						Operation: "file-write-create",
						Target:    leaf,
						Layer:     confine.FloorOutsideWriteRoots,
						Recovery:  confine.RecoverWriteRoot,
					},
				},
			},
		},
	})

	if checkpoints.requested == nil || checkpoints.requested.ApprovalPlan == nil {
		t.Fatal("expected post-command checkpoint to be raised for accessible execute-only ancestor")
	}
	plan := checkpoints.requested.ApprovalPlan
	if !plan.AfterRefusal {
		t.Fatal("post-command checkpoint plan did not set AfterRefusal=true")
	}
	// AfterRefusal disables single-use "Allow once" up front.
	once, ok := plan.Option("path_access_once")
	if !ok || !once.Disabled {
		t.Fatalf("path_access_once should be disabled on post-command card: %+v", once)
	}
	chatOpt, ok := plan.Option("path_access_chat")
	if !ok || len(chatOpt.Authority) != 1 {
		t.Fatalf("expected path_access_chat option with 1 delta, got %+v", chatOpt)
	}
	delta := chatOpt.Authority[0]
	if !delta.RequireCheckedPathIdentity || len(delta.CheckedPathIdentities) == 0 || delta.CheckedPathIdentities[tempParent] == "" || delta.CheckedPathIdentities[base] == "" {
		t.Fatalf("offer did not bind checked path identities for ancestors: require=%v ids=%+v", delta.RequireCheckedPathIdentity, delta.CheckedPathIdentities)
	}

	// Simulate later access after grant is installed for the valid ancestor (base).
	runtime.SetPathGrantsSource(func(session, _ string) []pathgrant.Path {
		if session != "chat-2" {
			return nil
		}
		return []pathgrant.Path{{Path: base, Access: pathgrant.AccessWrite, Tree: true}}
	}, pathgrant.AccessWrite)
	later, err := broker.Authorize(t.Context(), command.SandboxWriteRootAsk{
		SessionID:         "chat-2",
		ProjectDir:        t.TempDir(),
		ToolCallID:        "call-later",
		ToolName:          "command",
		ProposedWriteRoot: filepath.Join(base, "sub", "out.txt"),
	})
	testutil.FailErr(t, "later access after grant", err)
	if !later.Authorized || later.Raised {
		t.Fatalf("later access after grant = %+v, want Authorized=true Raised=false", later)
	}
}
