//go:build darwin || linux

package session

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/gate"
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
