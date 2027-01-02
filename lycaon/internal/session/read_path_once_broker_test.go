package session

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/gate"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/pathgrant"
	"github.com/lycaon/lycaon/internal/session/approvalstate"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/settings/settingstest"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools/native/command"
	"github.com/lycaon/lycaon/pkg/api"
)

type allowOncePathCheckpoints struct {
	hitl.CheckpointManager
}

func (allowOncePathCheckpoints) ApprovalReviewSuppressed(context.Context, string, string) (bool, error) {
	return false, nil
}

func (allowOncePathCheckpoints) RequestCheckpoint(_ context.Context, _ hitl.CheckpointRequest) (*hitl.CheckpointResponse, error) {
	return &hitl.CheckpointResponse{
		CheckpointID: "cp-once",
		Status:       api.CheckpointStatusApproved,
		Result:       &hitl.DecisionResult{Approved: true, OptionID: "path_access_once"},
	}, nil
}

func (allowOncePathCheckpoints) PollCheckpoint(_ context.Context, _ string) (*hitl.CheckpointResponse, error) {
	return &hitl.CheckpointResponse{
		CheckpointID: "cp-once",
		Status:       api.CheckpointStatusApproved,
		Result:       &hitl.DecisionResult{Approved: true, OptionID: "path_access_once"},
	}, nil
}

func TestAuthorizeReadAllowOnceOnFolderReturnsTreeReadAccess(t *testing.T) {
	dir := pathgrant.Canonical(t.TempDir())
	fileInside := filepath.Join(dir, "inside.txt")
	testutil.FailErr(t, "write file inside folder", os.WriteFile(fileInside, []byte("ok"), 0o600))

	ruleGate := settings.NewRuleApprovalGate(nil, settingstest.EmptySources()).(*settings.RuleApprovalGate)
	writeRT := approvalstate.NewSandboxPathGrantRuntime()
	readRT := approvalstate.NewSandboxPathGrantRuntime()
	broker := &WriteRootCheckpointBroker{
		Store:       testutil.StandaloneChats{},
		Checkpoints: allowOncePathCheckpoints{},
		Runtime:     writeRT,
		ReadRuntime: readRT,
		Authority:   ruleGate,
		Posture:     func(string) gate.Posture { return gate.PostureStrict },
	}
	res, err := broker.AuthorizeRead(t.Context(), command.SandboxReadPathAsk{
		SessionID:        "chat-once",
		ProjectID:        "proj-once",
		ProjectDir:       t.TempDir(),
		ToolCallID:       "call-once",
		Command:          "ls " + dir,
		ProposedReadPath: dir,
		ReadDenyPaths:    []string{dir},
	})
	testutil.FailErr(t, "AuthorizeRead allow once", err)
	if !res.Authorized {
		t.Fatalf("read_path not authorized: %+v", res)
	}
	if res.Access == nil || !pathgrant.CoversCanonicalTarget(*res.Access, fileInside, pathgrant.AccessRead) {
		t.Fatalf("Access = %+v, want tree read grant covering %q", res.Access, fileInside)
	}
}
