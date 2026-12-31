package sourceapi

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/api/gitadmin"
	"github.com/lycaon/lycaon/internal/board"
	"github.com/lycaon/lycaon/internal/git"
	"github.com/lycaon/lycaon/internal/gitrepo"
	"github.com/lycaon/lycaon/internal/pagedview"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/project/worktrees"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/gittest"
	"github.com/lycaon/lycaon/internal/textfile"
	wire "github.com/lycaon/lycaon/pkg/api"
)

func TestAcquireRetainedSourceInSameWorkspace(t *testing.T) {
	server := newSourceHandlerFixture(t)
	scope := pagedview.Scope{Person: "person-1", Project: "project-1"}
	workspaceID := "ws-shared-1"

	held := &sourceView{scope: scope, workspaceID: workspaceID, sessionID: "chat-session-1", state: "ready"}
	id, err := server.Views.sourceViewRegistry().registry.Put(scope, held, 1, func(*sourceView) {})
	testutil.FailErr(t, "put held view", err)
	held.id = id

	// Unscoped file views share retained sources within the workspace.
	unscopedView := &sourceView{id: uuid.NewString(), scope: scope, workspaceID: workspaceID, sessionID: ""}
	source := &wire.RetainedComparisonSource{ViewID: held.id, Comparison: "current"}

	acquired, release, err := server.ComparisonViews.acquireRetainedSource(unscopedView, source)
	testutil.FailErr(t, "acquire retained source across session and unscoped view in same workspace", err)
	if acquired.id != held.id {
		t.Fatalf("acquired view id = %q, want %q", acquired.id, held.id)
	}
	release()

	// Peer chats in unbranched workspaces share retained sources.
	peerChatView := &sourceView{id: uuid.NewString(), scope: scope, workspaceID: workspaceID, sessionID: "chat-session-2"}
	acquiredPeer, releasePeer, err := server.ComparisonViews.acquireRetainedSource(peerChatView, source)
	testutil.FailErr(t, "acquire retained source across peer chats in same workspace", err)
	if acquiredPeer.id != held.id {
		t.Fatalf("acquired view id = %q, want %q", acquiredPeer.id, held.id)
	}
	releasePeer()

	otherWorkspaceView := &sourceView{id: uuid.NewString(), scope: scope, workspaceID: "ws-different", sessionID: "chat-session-1"}
	if _, _, err := server.ComparisonViews.acquireRetainedSource(otherWorkspaceView, source); err == nil {
		t.Fatal("expected error acquiring retained source from different workspace, got nil")
	}
}

func TestValidateSourceComparisonIntentAcceptsDeclaredModesAndRejectsUnknown(t *testing.T) {
	for _, mode := range wire.AllSourceComparisonDisplayModeValues() {
		if err := validateSourceComparisonIntent(wire.SourceComparisonIntent{Mode: mode}); err != nil {
			t.Fatalf("declared mode %q rejected: %v", mode, err)
		}
	}
	for _, invalid := range []wire.SourceComparisonDisplayMode{"", "unknown-mode", "FULL"} {
		if err := validateSourceComparisonIntent(wire.SourceComparisonIntent{Mode: invalid}); err == nil {
			t.Fatalf("invalid mode %q accepted, want rejection", invalid)
		}
	}
}

func TestLoadCommitComparisonMissingRootNeverReadsMainCheckout(t *testing.T) {
	ctx := t.Context()
	base := gitrepo.CanonicalDir(t.TempDir())
	primary := filepath.Join(base, "primary")
	linked := filepath.Join(base, "linked")
	testutil.FailErr(t, "create main checkout", os.Mkdir(primary, 0o755))
	testutil.FailErr(t, "write initial file", os.WriteFile(filepath.Join(primary, "README"), []byte("base\n"), 0o644))
	gittest.InitCommit(t, primary, "initial")
	gittest.Run(t, primary, "worktree", "add", "-b", "linked", linked)

	// The attached subfolder exists only on main. An independent repository
	// occupies its path in the linked checkout, blocking projection there.
	blocked := filepath.Join(linked, "nested")
	testutil.FailErr(t, "create nested checkout", os.Mkdir(blocked, 0o755))
	gittest.Init(t, blocked)
	nested := filepath.Join(primary, "nested")
	testutil.FailErr(t, "create attached folder", os.Mkdir(nested, 0o755))
	const committed = "main commit\n"
	const working = "main working copy\n"
	path := filepath.Join(nested, "a.txt")
	testutil.FailErr(t, "write main file", os.WriteFile(path, []byte(committed), 0o644))
	gittest.CommitAll(t, primary, "add nested file on main")
	oid := strings.TrimSpace(gittest.Run(t, primary, "rev-parse", "HEAD:nested/a.txt"))
	testutil.FailErr(t, "edit main file", os.WriteFile(path, []byte(working), 0o644))

	proj := &project.Project{
		ID: testdbseed.DefaultProjectID,
		Roots: []project.Root{
			{ID: "root-main", Path: primary, IsPrimary: true},
			{ID: "root-nested", Path: nested},
		},
	}
	database := testdbfixture.Open(t, "store.db")
	testdbseed.InsertProjectRootWithID(t, database, proj.ID, "root-main", primary)
	inventory := worktrees.New(database, worktrees.Options{})
	items, err := inventory.Read(ctx, worktrees.RepoSpec{
		ProjectID: proj.ID, RepoID: git.DeriveRepoID(primary), Toplevel: primary,
	})
	testutil.FailErr(t, "read worktree inventory", err)
	var linkedID string
	for _, item := range items {
		if item.WorktreePath == linked {
			linkedID = item.ID
		}
	}
	if linkedID == "" {
		t.Fatalf("linked checkout %q missing from inventory %+v", linked, items)
	}

	comparisons := &Comparisons{Git: &gitadmin.Handler{
		Board:     &board.SnapshotBuilder{Git: git.NewManager()},
		Worktrees: inventory,
	}}
	digest := textfile.SHA256([]byte(working))
	source := wire.CommitComparisonSource{
		RootID: "root-nested", Path: "a.txt", BeforeBlobOID: oid, ExpectedAfterSHA256: &digest,
	}
	main, err := comparisons.loadCommitComparison(ctx, proj, source, nil)
	testutil.FailErr(t, "compare on main", err)
	if main.Before.Content != committed || main.After.Content != working {
		t.Fatalf("main comparison did not expose both controls: %+v", main)
	}

	source.WorktreeID = linkedID
	history, err := comparisons.loadCommitComparison(ctx, proj, source, nil)
	testutil.FailErr(t, "compare historical linked file", err)
	if history.Before.Availability != wire.SourceContentAvailabilityUnavailable || history.Before.Content != "" ||
		history.After.Availability != wire.SourceContentAvailabilityUnavailable || history.After.Content != "" {
		t.Errorf("comparison exposed a side from outside the selected checkout: %+v", history)
	}

	source.ExpectedAfterSHA256 = nil
	live, err := comparisons.loadCommitComparison(ctx, proj, source, nil)
	var failure *comparisonFailure
	if !errors.As(err, &failure) || failure.code != wire.ApiErrorCodeWorktreeUnavailable || live.Before.Content != "" || live.After.Content != "" {
		t.Fatalf("live comparison = %+v, error = %+v", live, err)
	}
}
