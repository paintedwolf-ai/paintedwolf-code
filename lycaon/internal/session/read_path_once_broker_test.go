package session

import (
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
)

func TestAuthorizeReadAllowOnceOnFolderReturnsTreeReadAccess(t *testing.T) {
	dir := pathgrant.Canonical(t.TempDir())
	fileInside := filepath.Join(dir, "inside.txt")
	testutil.FailErr(t, "write file inside folder", os.WriteFile(fileInside, []byte("ok"), 0o600))

	ruleGate := settings.NewRuleApprovalGate(nil, settingstest.EmptySources()).(*settings.RuleApprovalGate)
	writeRT := approvalstate.NewSandboxPathGrantRuntime()
	readRT := approvalstate.NewSandboxPathGrantRuntime()
	chks := &captureApproveCheckpoints{gate: ruleGate, selectRung: hitl.ApprovalRungOnce}
	broker := &WriteRootCheckpointBroker{
		Store:       testutil.StandaloneChats{},
		Checkpoints: chks,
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
