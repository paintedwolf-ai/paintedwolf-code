package blueprint

import (
	"context"
	"errors"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"testing"

	"github.com/lycaon/lycaon/internal/blueprintfile"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestUpdateRetargetsProvisionalPathOnce(t *testing.T) {
	projectDir := t.TempDir()
	sqlDB := testdbfixture.Open(t, "store.db")
	testdbseed.InsertProjectRoot(t, sqlDB, testdbseed.DefaultProjectID, projectDir)
	mgr := NewManager(NewFileStoreForTest(projectDir))
	ctx := context.Background()

	bp, err := mgr.Create(ctx, testdbseed.DefaultProjectID, blueprintfile.PlaceholderTitle, "", "plan", "")
	testutil.FailErr(t, "Create", err)
	from := bp.Path
	if !IsProvisionalPath(from) {
		t.Fatalf("minted path %q should be provisional", from)
	}

	title := "Ship OAuth"
	updated, err := mgr.Update(ctx, testdbseed.DefaultProjectID, from, nil, &title)
	testutil.FailErr(t, "first title Update", err)
	if updated.Path == from {
		t.Fatal("provisional path must move onto the declared slug")
	}
	if IsProvisionalPath(updated.Path) {
		t.Fatalf("retargeted path still provisional: %q", updated.Path)
	}
	if got := PathFileStem(updated.Path); got != "ship-oauth" {
		t.Fatalf("stem = %q want ship-oauth", got)
	}
	if _, err := mgr.Get(ctx, testdbseed.DefaultProjectID, from); err == nil {
		t.Fatal("old provisional path must be gone")
	}

	next := "Ship OAuth v2"
	again, err := mgr.Update(ctx, testdbseed.DefaultProjectID, updated.Path, nil, &next)
	testutil.FailErr(t, "second title Update", err)
	if again.Path != updated.Path {
		t.Fatalf("locked path moved: %q → %q", updated.Path, again.Path)
	}
	if ParseTitleFrontmatter(again.Content) != next {
		t.Fatalf("frontmatter title = %q", ParseTitleFrontmatter(again.Content))
	}
}

func TestRetargetToTitleNoopForPlaceholderAndLocked(t *testing.T) {
	projectDir := t.TempDir()
	sqlDB := testdbfixture.Open(t, "store.db")
	testdbseed.InsertProjectRoot(t, sqlDB, testdbseed.DefaultProjectID, projectDir)
	mgr := NewManager(NewFileStoreForTest(projectDir))
	ctx := context.Background()

	bp, err := mgr.Create(ctx, testdbseed.DefaultProjectID, blueprintfile.PlaceholderTitle, "", "plan", "")
	testutil.FailErr(t, "Create", err)
	got, err := mgr.RetargetToTitle(ctx, testdbseed.DefaultProjectID, bp.Path, blueprintfile.PlaceholderTitle)
	testutil.FailErr(t, "placeholder retarget", err)
	if got != bp.Path {
		t.Fatalf("placeholder moved %q → %q", bp.Path, got)
	}

	locked, err := mgr.Create(ctx, testdbseed.DefaultProjectID, "Add OAuth", ConventionPath("add-oauth.md"), "plan", "")
	testutil.FailErr(t, "Create locked", err)
	got, err = mgr.RetargetToTitle(ctx, testdbseed.DefaultProjectID, locked.Path, "Something Else")
	testutil.FailErr(t, "locked retarget", err)
	if got != locked.Path {
		t.Fatalf("locked path moved %q → %q", locked.Path, got)
	}
}

func TestMintCollisionUsesNumericSuffix(t *testing.T) {
	projectDir := t.TempDir()
	sqlDB := testdbfixture.Open(t, "store.db")
	testdbseed.InsertProjectRoot(t, sqlDB, testdbseed.DefaultProjectID, projectDir)
	mgr := NewManager(NewFileStoreForTest(projectDir))
	ctx := context.Background()

	first, err := mgr.Create(ctx, testdbseed.DefaultProjectID, "Add OAuth", "", "plan", "")
	testutil.FailErr(t, "Create first", err)
	second, err := mgr.Create(ctx, testdbseed.DefaultProjectID, "Add OAuth", "", "plan", "")
	testutil.FailErr(t, "Create second", err)
	if first.Path == second.Path {
		t.Fatal("collision must mint a distinct path")
	}
	if PathFileStem(second.Path) != "add-oauth-2" {
		t.Fatalf("collision stem = %q want add-oauth-2", PathFileStem(second.Path))
	}
	if IsProvisionalPath(second.Path) {
		t.Fatalf("declared collision path should be locked: %q", second.Path)
	}
}

func TestRetargetAvoidsPathWithPriorApprovalHistory(t *testing.T) {
	projectDir := t.TempDir()
	sqlDB := testdbfixture.Open(t, "store.db")
	testdbseed.InsertProjectRoot(t, sqlDB, testdbseed.DefaultProjectID, projectDir)
	approvals := NewApprovalStore(sqlDB, nil)
	mgr := NewManager(NewFileStoreForTest(projectDir))
	mgr.Approvals = approvals
	ctx := context.Background()

	// Seed a prior approval row at the target slug with no file on disk.
	occupied := ConventionPath("ship-oauth.md")
	_, err := sqlDB.ExecContext(ctx, `
		INSERT INTO blueprint_approvals (project_id, path, content_digest, workflow_revision, status, approved_at, approved_via, approved_by_person_id, session_id)
		VALUES (?, ?, ?, 0, 'revoked', '2026-01-01T00:00:00Z', 'api', (SELECT id FROM people WHERE role = 'owner'), 'sess-approval')`,
		testdbseed.DefaultProjectID, occupied, ContentDigest("old"))
	testutil.FailErr(t, "seed prior approval", err)

	bp, err := mgr.Create(ctx, testdbseed.DefaultProjectID, blueprintfile.PlaceholderTitle, "", "plan", "")
	testutil.FailErr(t, "Create", err)
	from := bp.Path
	_, err = sqlDB.ExecContext(ctx, `
		INSERT INTO blueprint_approvals (project_id, path, content_digest, workflow_revision, status, approved_at, approved_via, approved_by_person_id, session_id)
		VALUES (?, ?, ?, 0, 'approved', '2026-01-02T00:00:00Z', 'api', (SELECT id FROM people WHERE role = 'owner'), 'sess-approval')`,
		testdbseed.DefaultProjectID, from, ContentDigest(bp.Content))
	testutil.FailErr(t, "seed provisional approval", err)

	to, err := mgr.RetargetToTitle(ctx, testdbseed.DefaultProjectID, from, "Ship OAuth")
	testutil.FailErr(t, "RetargetToTitle", err)
	if to == occupied {
		t.Fatalf("retarget collided with prior approval path %q", occupied)
	}
	if got := PathFileStem(to); got != "ship-oauth-2" {
		t.Fatalf("retargeted stem = %q, want ship-oauth-2", got)
	}
	if _, err := mgr.Get(ctx, testdbseed.DefaultProjectID, to); err != nil {
		t.Fatalf("moved file missing at %q: %v", to, err)
	}
	ok, err := approvals.Approved(ctx, testdbseed.DefaultProjectID, to, ContentDigest(bp.Content))
	testutil.FailErr(t, "Approved after retarget", err)
	if !ok {
		t.Fatalf("approval did not relocate to %q", to)
	}
}

func TestRetargetRollsBackFileAndApprovalWhenAfterRetargetFails(t *testing.T) {
	projectDir := t.TempDir()
	sqlDB := testdbfixture.Open(t, "store.db")
	testdbseed.InsertProjectRoot(t, sqlDB, testdbseed.DefaultProjectID, projectDir)
	approvals := NewApprovalStore(sqlDB, nil)
	mgr := NewManager(NewFileStoreForTest(projectDir))
	mgr.Approvals = approvals
	ctx := context.Background()

	bp, err := mgr.Create(ctx, testdbseed.DefaultProjectID, blueprintfile.PlaceholderTitle, "", "plan", "")
	testutil.FailErr(t, "Create", err)
	from := bp.Path
	_, err = sqlDB.ExecContext(ctx, `
		INSERT INTO blueprint_approvals (project_id, path, content_digest, workflow_revision, status, approved_at, approved_via, approved_by_person_id, session_id)
		VALUES (?, ?, ?, 0, 'approved', '2026-01-02T00:00:00Z', 'api', (SELECT id FROM people WHERE role = 'owner'), 'sess-approval')`,
		testdbseed.DefaultProjectID, from, ContentDigest(bp.Content))
	testutil.FailErr(t, "seed provisional approval", err)

	mgr.AfterRetarget = func(_ context.Context, _, _, _ string) error {
		return errors.New("after retarget failed")
	}

	if _, err := mgr.RetargetToTitle(ctx, testdbseed.DefaultProjectID, from, "Ship OAuth"); err == nil {
		t.Fatal("expected RetargetToTitle to fail when AfterRetarget fails")
	}
	if _, err := mgr.Get(ctx, testdbseed.DefaultProjectID, from); err != nil {
		t.Fatalf("file was not rolled back to %q: %v", from, err)
	}
	if _, err := mgr.Get(ctx, testdbseed.DefaultProjectID, ConventionPath("ship-oauth.md")); err == nil {
		t.Fatal("destination file should not remain after rollback")
	}
	ok, err := approvals.Approved(ctx, testdbseed.DefaultProjectID, from, ContentDigest(bp.Content))
	testutil.FailErr(t, "Approved after rollback", err)
	if !ok {
		t.Fatalf("approval row was not rolled back to %q", from)
	}
}

func TestRetargetRollsBackFileAndApprovalWhenRequestContextIsCancelled(t *testing.T) {
	projectDir := t.TempDir()
	sqlDB := testdbfixture.Open(t, "store.db")
	testdbseed.InsertProjectRoot(t, sqlDB, testdbseed.DefaultProjectID, projectDir)
	approvals := NewApprovalStore(sqlDB, nil)
	mgr := NewManager(NewFileStoreForTest(projectDir))
	mgr.Approvals = approvals

	reqCtx, cancel := context.WithCancel(context.Background())
	defer cancel()

	bp, err := mgr.Create(reqCtx, testdbseed.DefaultProjectID, blueprintfile.PlaceholderTitle, "", "plan", "")
	testutil.FailErr(t, "Create", err)
	from := bp.Path
	_, err = sqlDB.ExecContext(reqCtx, `
		INSERT INTO blueprint_approvals (project_id, path, content_digest, workflow_revision, status, approved_at, approved_via, approved_by_person_id, session_id)
		VALUES (?, ?, ?, 0, 'approved', '2026-01-02T00:00:00Z', 'api', (SELECT id FROM people WHERE role = 'owner'), 'sess-approval')`,
		testdbseed.DefaultProjectID, from, ContentDigest(bp.Content))
	testutil.FailErr(t, "seed provisional approval", err)

	mgr.AfterRetarget = func(_ context.Context, _, _, _ string) error {
		cancel()
		return reqCtx.Err()
	}

	if _, err := mgr.RetargetToTitle(reqCtx, testdbseed.DefaultProjectID, from, "Ship OAuth"); err == nil {
		t.Fatal("expected RetargetToTitle to fail when request context is cancelled")
	}

	verifyCtx := context.Background()
	if _, err := mgr.Get(verifyCtx, testdbseed.DefaultProjectID, from); err != nil {
		t.Fatalf("file was not rolled back to %q under cancelled request context: %v", from, err)
	}
	if _, err := mgr.Get(verifyCtx, testdbseed.DefaultProjectID, ConventionPath("ship-oauth.md")); err == nil {
		t.Fatal("destination file remained after rollback under cancelled request context")
	}
	ok, err := approvals.Approved(verifyCtx, testdbseed.DefaultProjectID, from, ContentDigest(bp.Content))
	testutil.FailErr(t, "Approved after cancelled-context rollback", err)
	if !ok {
		t.Fatalf("approval row was not rolled back to %q under cancelled request context", from)
	}
}

// Two chats can choose one title at the same moment. When the approval cannot
// follow the file, both stay where they were.
func TestRetargetPutsTheFileBackWhenItsApprovalCannotMove(t *testing.T) {
	projectDir := t.TempDir()
	sqlDB := testdbfixture.Open(t, "store.db")
	testdbseed.InsertProjectRoot(t, sqlDB, testdbseed.DefaultProjectID, projectDir)
	approvals := NewApprovalStore(sqlDB, nil)
	mgr := NewManager(NewFileStoreForTest(projectDir))
	mgr.Approvals = approvals
	ctx := t.Context()
	approve := func(path, digest string) {
		t.Helper()
		_, err := sqlDB.ExecContext(ctx, `
			INSERT INTO blueprint_approvals (project_id, path, content_digest, workflow_revision, status, approved_at, approved_via, approved_by_person_id, session_id)
			VALUES (?, ?, ?, 0, 'approved', '2026-01-02T00:00:00Z', 'api', (SELECT id FROM people WHERE role = 'owner'), 'sess-approval')`,
			testdbseed.DefaultProjectID, path, digest)
		testutil.FailErr(t, "approve "+path, err)
	}

	bp, err := mgr.Create(ctx, testdbseed.DefaultProjectID, blueprintfile.PlaceholderTitle, "", "plan", "")
	testutil.FailErr(t, "Create", err)
	digest := ContentDigest(bp.Content)
	approve(bp.Path, digest)
	var destination string
	mgr.BeforeRetarget = func(_ context.Context, _, _, to string) {
		destination = to
		approve(to, ContentDigest("another chat"))
	}

	if _, err := mgr.RetargetToTitle(ctx, testdbseed.DefaultProjectID, bp.Path, "Ship OAuth"); err == nil {
		t.Fatal("retarget onto an approved path succeeded")
	}
	if _, err := mgr.Get(ctx, testdbseed.DefaultProjectID, bp.Path); err != nil {
		t.Fatalf("the file is not back at %q: %v", bp.Path, err)
	}
	if _, err := mgr.Get(ctx, testdbseed.DefaultProjectID, destination); !errors.Is(err, ErrNotFound) {
		t.Fatalf("reading %q = %v, want ErrNotFound", destination, err)
	}
	ok, err := approvals.Approved(ctx, testdbseed.DefaultProjectID, bp.Path, digest)
	testutil.FailErr(t, "Approved", err)
	if !ok {
		t.Fatal("the blueprint lost its approval")
	}
}

// A stopped listing is an error, never a list that merely looks short.
func TestStoppedListIsAnError(t *testing.T) {
	store := NewFileStoreForTest(t.TempDir())
	_, err := NewManager(store).Create(t.Context(), testdbseed.DefaultProjectID, "Add OAuth", "", "plan", "")
	testutil.FailErr(t, "Create", err)
	stopped, cancel := context.WithCancel(t.Context())
	cancel()
	if items, err := store.List(stopped, testdbseed.DefaultProjectID); !errors.Is(err, context.Canceled) || items != nil {
		t.Fatalf("List = (%+v, %v), want context.Canceled", items, err)
	}
}
