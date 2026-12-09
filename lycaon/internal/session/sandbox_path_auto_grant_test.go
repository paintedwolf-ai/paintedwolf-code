package session

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/pathgrant"
	"github.com/lycaon/lycaon/internal/session/approvalstate"
	"github.com/lycaon/lycaon/internal/session/store/storetest"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/settings/settingstest"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools/native/command"
	"github.com/lycaon/lycaon/pkg/api"
)

// recordingChatGrantCheckpoints records chat grants persisted outside a card.
type recordingChatGrantCheckpoints struct {
	unusedWriteRootCheckpoints
	sources []string
	grants  []hitl.ApprovalGrant
}

func (c *recordingChatGrantCheckpoints) RecordChatGrant(_ context.Context, source string, grant hitl.ApprovalGrant) error {
	c.sources = append(c.sources, source)
	c.grants = append(c.grants, grant)
	return nil
}

// With approvals off, a path request becomes a persisted chat grant that the
// broker's session and project lookups then report.
func TestApprovalsOffPathRequestsBecomePersistedChatGrants(t *testing.T) {
	store := storetest.New(t, testdbseed.DefaultProjectID)
	chat, err := store.Sessions.Create(t.Context(), api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create chat", err)
	approvals, err := settings.NewApprovalStoreAt(filepath.Join(t.TempDir(), "approvals.yaml"))
	testutil.FailErr(t, "create approval store", err)
	authority := settings.NewRuleApprovalGate(approvals, settingstest.EmptySources())
	ruleGate := authority.(*settings.RuleApprovalGate)
	writeRT := approvalstate.NewSandboxPathGrantRuntime()
	writeRT.SetPathGrantsSource(ruleGate.PathGrants, pathgrant.AccessWrite)
	readRT := approvalstate.NewSandboxPathGrantRuntime()
	readRT.SetPathGrantsSource(ruleGate.PathGrants, pathgrant.AccessRead)
	checkpoints := &recordingChatGrantCheckpoints{unusedWriteRootCheckpoints: unusedWriteRootCheckpoints{t: t}}
	broker := &WriteRootCheckpointBroker{
		Checkpoints: checkpoints, Store: store.Sessions, Runtime: writeRT, ReadRuntime: readRT, Authority: authority,
		ApprovalsDisabled: func(string) bool { return true },
	}

	outside := fspath.CanonicalPath(t.TempDir())
	writeRoot := filepath.Join(outside, "build")
	testutil.FailErr(t, "create write root", os.Mkdir(writeRoot, 0o755))
	readFile := filepath.Join(outside, "notes.txt")
	testutil.FailErr(t, "write read target", os.WriteFile(readFile, []byte("notes"), 0o600))

	wrote, err := broker.Authorize(t.Context(), command.SandboxWriteRootAsk{SessionID: chat.ID, ToolCallID: "call-write", ProposedWriteRoot: writeRoot})
	testutil.FailErr(t, "Authorize write", err)
	read, err := broker.AuthorizeRead(t.Context(), command.SandboxReadPathAsk{SessionID: chat.ID, ToolCallID: "call-read", ProposedReadPath: readFile})
	testutil.FailErr(t, "AuthorizeRead", err)
	if !wrote.Authorized || wrote.Raised || !read.Authorized || read.Raised {
		t.Fatalf("approvals off must authorize without a card: write=%+v read=%+v", wrote, read)
	}
	if !slices.Equal(checkpoints.sources, []string{"auto:call-write", "auto:call-read"}) {
		t.Fatalf("persisted grant sources = %v", checkpoints.sources)
	}
	for _, grant := range checkpoints.grants {
		if grant.Source != "auto" || grant.Scope != hitl.ApprovalGrantScopeChat || grant.ChatSessionID != chat.ID {
			t.Fatalf("persisted grant = %+v, want an auto chat grant for %s", grant, chat.ID)
		}
	}

	ctx := t.Context()
	if got := broker.SessionWriteRoots(ctx, chat.ID, ""); !slices.Contains(got, pathgrant.Canonical(writeRoot)) {
		t.Fatalf("SessionWriteRoots = %v, want %s", got, writeRoot)
	}
	if got := broker.SessionWriteRootsForProject(ctx, chat.ID, "", ""); !slices.Contains(got, pathgrant.Canonical(writeRoot)) {
		t.Fatalf("SessionWriteRootsForProject(session project) = %v, want %s", got, writeRoot)
	}
	if got := broker.SessionReadPathsForProject(ctx, chat.ID, "", testdbseed.DefaultProjectID); !slices.Contains(got, pathgrant.Canonical(readFile)) {
		t.Fatalf("SessionReadPathsForProject = %v, want %s", got, readFile)
	}
	if got := broker.SessionExactWriteGrants(ctx, chat.ID, ""); len(got) != 0 {
		t.Fatalf("a tree write root must not appear as an exact grant: %+v", got)
	}
	var nilBroker *WriteRootCheckpointBroker
	if nilBroker.SessionWriteRoots(ctx, chat.ID, "") != nil || nilBroker.SessionExactWriteGrants(ctx, chat.ID, "") != nil ||
		nilBroker.SessionWriteRootsForProject(ctx, chat.ID, "", "") != nil || nilBroker.SessionReadPathsForProject(ctx, chat.ID, "", "") != nil {
		t.Fatal("an unconfigured broker reports no grants")
	}
}
