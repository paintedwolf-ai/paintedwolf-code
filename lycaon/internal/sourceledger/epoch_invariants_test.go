package sourceledger

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/sourcebranch"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/workspacebaseline"
	"github.com/lycaon/lycaon/pkg/api"
)

func openEpochTestStore(t *testing.T, projectID string) *Store {
	t.Helper()
	ctx := t.Context()
	sqlDB, err := db.Open(filepath.Join(t.TempDir(), "epoch.db"))
	testutil.FailErr(t, "open db", err)
	t.Cleanup(func() { _ = sqlDB.Close() })
	now := time.Date(2026, 12, 22, 1, 0, 0, 0, time.UTC).Format(time.RFC3339)
	_, err = sqlDB.ExecContext(ctx, `INSERT INTO projects (id, name, last_opened_at, created_at) VALUES (?, ?, ?, ?)`,
		projectID, "demo", now, now)
	testutil.FailErr(t, "seed project", err)
	for i, r := range []struct {
		id, label string
		primary   int
	}{
		{"r1", "app", 1},
		{"r2", "lib", 0},
	} {
		_, err = sqlDB.ExecContext(ctx, `INSERT INTO project_roots (id, project_id, path, label, is_primary, added_at) VALUES (?, ?, ?, ?, ?, ?)`,
			r.id, projectID, filepath.Join(t.TempDir(), fmt.Sprintf("root-%d", i)), r.label, r.primary, now)
		testutil.FailErr(t, "seed project root "+r.id, err)
	}
	return New(sqlDB, filepath.Join(t.TempDir(), "blobs"), Timing{})
}

func TestSourceChangesOrderAndReplayAcrossRootsAndPageBoundaries(t *testing.T) {
	store := openEpochTestStore(t, "p1")
	ctx := t.Context()
	now := time.Date(2026, 12, 22, 1, 0, 0, 0, time.UTC)

	// Interleave 7 effects across two roots (5 on r1, 2 on r2), including a rename
	// and a late-appearing path past the page boundary.
	testutil.FailErr(t, "r1 create a", store.Record(ctx, RecordInput{
		RecordLocation: RecordLocation{RootID: "r1", Path: "a.go", EntryKind: EntryKindFile},
		ProjectID:      "p1", Op: api.SourceChangeOpCreate, Origin: api.SourceChangeOriginAgent,
		SessionID: "s1", After: []byte("package a\n"), TS: now,
	}))
	testutil.FailErr(t, "r2 create b", store.Record(ctx, RecordInput{
		RecordLocation: RecordLocation{RootID: "r2", Path: "b.go", EntryKind: EntryKindFile},
		ProjectID:      "p1", Op: api.SourceChangeOpCreate, Origin: api.SourceChangeOriginUser,
		After: []byte("package b\n"), TS: now.Add(time.Second),
	}))
	testutil.FailErr(t, "r1 rename a", store.Record(ctx, RecordInput{
		RecordLocation: RecordLocation{RootID: "r1", Path: "a_moved.go", FromRootID: "r1", FromPath: "a.go", EntryKind: EntryKindFile},
		ProjectID:      "p1", Op: api.SourceChangeOpRename, Origin: api.SourceChangeOriginAgent,
		SessionID: "s1", Before: []byte("package a\n"), After: []byte("package a\n"), TS: now.Add(2 * time.Second),
	}))
	for i := range 3 {
		testutil.FailErr(t, "r1 edit", store.Record(ctx, RecordInput{
			RecordLocation: RecordLocation{RootID: "r1", Path: fmt.Sprintf("f%d.go", i), EntryKind: EntryKindFile},
			ProjectID:      "p1", Op: api.SourceChangeOpCreate, Origin: api.SourceChangeOriginAgent,
			SessionID: "s1", After: []byte(fmt.Sprintf("v%d\n", i)), TS: now.Add(time.Duration(3+i) * time.Second),
		}))
	}
	testutil.FailErr(t, "r2 create b2", store.Record(ctx, RecordInput{
		RecordLocation: RecordLocation{RootID: "r2", Path: "b2.go", EntryKind: EntryKindFile},
		ProjectID:      "p1", Op: api.SourceChangeOpCreate, Origin: api.SourceChangeOriginUser,
		After: []byte("package b2\n"), TS: now.Add(6 * time.Second),
	}))
	testutil.FailErr(t, "r1 late path", store.Record(ctx, RecordInput{
		RecordLocation: RecordLocation{RootID: "r1", Path: "late.go", EntryKind: EntryKindFile},
		ProjectID:      "p1", Op: api.SourceChangeOpCreate, Origin: api.SourceChangeOriginAgent,
		SessionID: "s1", After: []byte("late\n"), TS: now.Add(7 * time.Second),
	}))

	// Replay r1 across page boundaries (PageSize=2) in the same epoch.
	var replayed []Effect
	var epoch string
	var afterSeq int64
	for page := 0; page < 10; page++ {
		snap, err := store.History.QueryRootEffects(ctx, RootEffectsQuery{
			ProjectID: "p1", Branch: sourcebranch.Trunk, RootID: "r1",
			HeldEpoch: epoch, AfterSeq: afterSeq, PageSize: 2,
		})
		testutil.FailErr(t, "paged replay r1", err)
		if epoch == "" {
			epoch = snap.Epoch
		} else if snap.Epoch != epoch {
			t.Fatalf("epoch changed unexpectedly: %q vs %q", snap.Epoch, epoch)
		}
		replayed = append(replayed, snap.Effects...)
		if !snap.HasMore {
			break
		}
		afterSeq = snap.NextAfterSeq
	}
	if len(replayed) != 6 {
		t.Fatalf("expected 6 replayed r1 effects across 3 pages, got %d", len(replayed))
	}
	for i := 1; i < len(replayed); i++ {
		if !(replayed[i-1].Ordinal < replayed[i].Ordinal) {
			t.Fatalf("non-monotonic ordinals at %d: %d >= %d", i, replayed[i-1].Ordinal, replayed[i].Ordinal)
		}
	}
	// Shared project ordinal interleaves r1 and r2 in global ledger order.
	snap2, err := store.History.QueryRootEffects(ctx, RootEffectsQuery{
		ProjectID: "p1", Branch: sourcebranch.Trunk, RootID: "r2",
	})
	testutil.FailErr(t, "query r2", err)
	if len(snap2.Effects) != 2 {
		t.Fatalf("expected 2 effects on r2, got %d", len(snap2.Effects))
	}
	if !(replayed[0].Ordinal < snap2.Effects[0].Ordinal && snap2.Effects[0].Ordinal < replayed[1].Ordinal) {
		t.Fatalf("expected interleaved project ordinals r1[0] < r2[0] < r1[1], got %d, %d, %d",
			replayed[0].Ordinal, snap2.Effects[0].Ordinal, replayed[1].Ordinal)
	}
	// Move is one row with from_path.
	if replayed[1].Op != api.SourceChangeOpRename || replayed[1].FromPath != "a.go" || replayed[1].Path != "a_moved.go" {
		t.Fatalf("expected single rename row from a.go -> a_moved.go, got %+v", replayed[1])
	}
	// Path filter on late.go finds the row past earlier pages with full-range scan.
	lateSnap, err := store.History.QueryRootEffects(ctx, RootEffectsQuery{
		ProjectID: "p1", Branch: sourcebranch.Trunk, RootID: "r1", Path: "late.go",
	})
	testutil.FailErr(t, "query late.go", err)
	if len(lateSnap.Effects) != 1 || lateSnap.Effects[0].Path != "late.go" {
		t.Fatalf("expected late.go match, got %+v", lateSnap.Effects)
	}
}

func TestSourceChangesResetDetectsLowerSortingEpoch(t *testing.T) {
	store := openEpochTestStore(t, "p1")
	ctx := t.Context()
	now := time.Date(2026, 12, 22, 1, 0, 0, 0, time.UTC)

	_, err := store.resetSourceHistory(ctx, "p1", "ffff-epoch-high")
	testutil.FailErr(t, "seed high epoch", err)
	testutil.FailErr(t, "create before reset", store.Record(ctx, RecordInput{
		RecordLocation: RecordLocation{RootID: "r1", Path: "a.go", EntryKind: EntryKindFile},
		ProjectID:      "p1", Op: api.SourceChangeOpCreate, Origin: api.SourceChangeOriginAgent,
		SessionID: "s1", After: []byte("v1\n"), TS: now,
	}))
	beforeSnap, err := store.History.QueryRootEffects(ctx, RootEffectsQuery{
		ProjectID: "p1", Branch: sourcebranch.Trunk, RootID: "r1",
	})
	testutil.FailErr(t, "query before reset", err)
	heldSeq := beforeSnap.Effects[0].Ordinal

	// Reset to an opaque epoch that sorts lexicographically LOWER than the old one.
	newEpoch, err := store.resetSourceHistory(ctx, "p1", "0000-epoch-low")
	testutil.FailErr(t, "reset to lower epoch", err)
	if !(newEpoch < beforeSnap.Epoch) {
		t.Fatalf("test fixture requires lower-sorting new epoch: %q vs %q", newEpoch, beforeSnap.Epoch)
	}
	testutil.FailErr(t, "create after reset", store.Record(ctx, RecordInput{
		RecordLocation: RecordLocation{RootID: "r1", Path: "b.go", EntryKind: EntryKindFile},
		ProjectID:      "p1", Op: api.SourceChangeOpCreate, Origin: api.SourceChangeOriginAgent,
		SessionID: "s1", After: []byte("v2\n"), TS: now.Add(time.Second),
	}))

	// Reader holding old (epoch, seq) detects reset BEFORE filtering by heldSeq.
	_, err = store.History.QueryRootEffects(ctx, RootEffectsQuery{
		ProjectID: "p1", Branch: sourcebranch.Trunk, RootID: "r1",
		HeldEpoch: beforeSnap.Epoch, AfterSeq: heldSeq,
	})
	var resetErr *ResetCursorError
	if !errors.As(err, &resetErr) {
		t.Fatalf("expected ResetCursorError on epoch mismatch, got %v", err)
	}
	if resetErr.HeldEpoch != beforeSnap.Epoch || resetErr.CurrentEpoch != newEpoch {
		t.Fatalf("unexpected ResetCursorError fields: %+v", resetErr)
	}
}

func TestSourceChangesOneSnapshotDuringPostCommitPause(t *testing.T) {
	store := openEpochTestStore(t, "p1")
	ctx := t.Context()
	now := time.Date(2026, 12, 22, 1, 0, 0, 0, time.UTC)

	committed := make(chan struct{})
	releaseWake := make(chan struct{})
	store.afterCommitHook = func() {
		close(committed)
		<-releaseWake
	}

	writeDone := make(chan error, 1)
	go func() {
		writeDone <- store.Record(ctx, RecordInput{
			RecordLocation: RecordLocation{RootID: "r1", Path: "snap.go", EntryKind: EntryKindFile},
			ProjectID:      "p1", Op: api.SourceChangeOpCreate, Origin: api.SourceChangeOriginAgent,
			SessionID: "s1", After: []byte("hello\n"), TS: now,
		})
	}()

	select {
	case <-committed:
	case err := <-writeDone:
		t.Fatalf("record failed before commit hook: %v", err)
	}
	snap, err := store.History.QueryRootEffects(ctx, RootEffectsQuery{
		ProjectID: "p1", Branch: sourcebranch.Trunk, RootID: "r1",
	})
	close(releaseWake)
	testutil.FailErr(t, "record", <-writeDone)
	testutil.FailErr(t, "query during pause", err)

	if len(snap.Effects) != 1 {
		t.Fatalf("expected 1 effect in snapshot, got %d", len(snap.Effects))
	}
	if snap.Ordinal < snap.Effects[0].Ordinal {
		t.Fatalf("torn snapshot: row ordinal %d exceeded snapshot ordinal %d", snap.Effects[0].Ordinal, snap.Ordinal)
	}
}

func TestSourceChangesParityClassesAndLinkLifecycle(t *testing.T) {
	store := openEpochTestStore(t, "p1")
	ctx := t.Context()
	now := time.Date(2026, 12, 22, 1, 0, 0, 0, time.UTC)

	inputs := []RecordInput{
		{
			RecordLocation: RecordLocation{RootID: "r1", Path: "p.txt", EntryKind: EntryKindFile},
			ProjectID:      "p1", Op: api.SourceChangeOpCreate, Origin: api.SourceChangeOriginExternal,
			After: []byte("v1\n"), TS: now,
		},
		{
			RecordLocation: RecordLocation{RootID: "r1", Path: "p.txt", EntryKind: EntryKindFile},
			ProjectID:      "p1", Op: api.SourceChangeOpWrite, Origin: api.SourceChangeOriginExternal,
			Before: []byte("v1\n"), After: []byte("v2\n"), TS: now.Add(time.Second),
		},
		{
			RecordLocation: RecordLocation{RootID: "r1", Path: "p.txt", EntryKind: EntryKindFile},
			ProjectID:      "p1", Op: api.SourceChangeOpWrite, ChangeClass: ChangeClassPermissionChange,
			Origin: api.SourceChangeOriginAgent, SessionID: "s1",
			Before: []byte("v2\n"), After: []byte("v2\n"), TS: now.Add(2 * time.Second),
		},
		{
			RecordLocation: RecordLocation{RootID: "r1", Path: "p2.txt", FromRootID: "r1", FromPath: "p.txt", EntryKind: EntryKindFile},
			ProjectID:      "p1", Op: api.SourceChangeOpRename, Origin: api.SourceChangeOriginExternal,
			Before: []byte("v2\n"), After: []byte("v2\n"), TS: now.Add(3 * time.Second),
		},
		// Brand-new symlink is "create", NOT "symlink_replace".
		{
			RecordLocation: RecordLocation{RootID: "r1", Path: "link.txt", EntryKind: EntryKindLink},
			ProjectID:      "p1", Op: api.SourceChangeOpCreate, Origin: api.SourceChangeOriginAgent,
			SessionID: "s1", After: []byte("target1.txt"), TS: now.Add(4 * time.Second),
		},
		// Replacing an existing symlink's target is "symlink_replace".
		{
			RecordLocation: RecordLocation{RootID: "r1", Path: "link.txt", EntryKind: EntryKindLink},
			ProjectID:      "p1", Op: api.SourceChangeOpWrite, ChangeClass: ChangeClassSymlinkReplace,
			Origin: api.SourceChangeOriginAgent, SessionID: "s1",
			Before: []byte("target1.txt"), After: []byte("target2.txt"), TS: now.Add(5 * time.Second),
		},
		// Renaming a symlink is "rename", NOT "symlink_replace".
		{
			RecordLocation: RecordLocation{RootID: "r1", Path: "link2.txt", FromRootID: "r1", FromPath: "link.txt", EntryKind: EntryKindLink},
			ProjectID:      "p1", Op: api.SourceChangeOpRename, Origin: api.SourceChangeOriginAgent,
			SessionID: "s1", Before: []byte("target2.txt"), After: []byte("target2.txt"), TS: now.Add(6 * time.Second),
		},
		{
			RecordLocation: RecordLocation{RootID: "r1", Path: "p2.txt", EntryKind: EntryKindFile},
			ProjectID:      "p1", Op: api.SourceChangeOpDelete, Origin: api.SourceChangeOriginExternal,
			Before: []byte("v2\n"), TS: now.Add(7 * time.Second),
		},
	}
	for _, in := range inputs {
		testutil.FailErr(t, "record parity class", store.Record(ctx, in))
	}

	snap, err := store.History.QueryRootEffects(ctx, RootEffectsQuery{
		ProjectID: "p1", Branch: sourcebranch.Trunk, RootID: "r1",
	})
	testutil.FailErr(t, "query parity effects", err)

	wantClasses := []string{
		ChangeClassCreate,
		ChangeClassEdit,
		ChangeClassPermissionChange,
		ChangeClassRename,
		ChangeClassCreate,         // link create
		ChangeClassSymlinkReplace, // link replace
		ChangeClassRename,         // link rename
		ChangeClassDelete,
	}
	if len(snap.Effects) != len(wantClasses) {
		t.Fatalf("expected %d rows (one per change), got %d", len(wantClasses), len(snap.Effects))
	}
	for i, want := range wantClasses {
		if snap.Effects[i].ChangeClass != want {
			t.Fatalf("row %d (op=%s kind=%s): got change_class=%q want %q",
				i, snap.Effects[i].Op, snap.Effects[i].EntryKind, snap.Effects[i].ChangeClass, want)
		}
	}
}

func TestVersionVisibilityUsesFrozenWorkerBaseline(t *testing.T) {
	store := openEpochTestStore(t, "p1")
	ctx := t.Context()
	now := time.Date(2026, 12, 22, 1, 0, 0, 0, time.UTC)

	branchRoot := t.TempDir()
	roots := []projectroot.RootRef{{ID: "r1", Label: "app", Path: branchRoot, IsPrimary: true}}

	// 1. Trunk records v0 -> v1 on src/shared.go before the worker forks.
	testutil.FailErr(t, "trunk v0", store.Record(ctx, RecordInput{
		RecordLocation: RecordLocation{RootID: "r1", Path: "src/shared.go", EntryKind: EntryKindFile},
		ProjectID:      "p1", BranchID: sourcebranch.Trunk, Op: api.SourceChangeOpCreate,
		Origin: api.SourceChangeOriginUser, After: []byte("trunk-v0\n"), TS: now,
	}))
	v0, err := store.History.ResolveHead(ctx, "p1", sourcebranch.Trunk, "r1", "src/shared.go")
	testutil.FailErr(t, "resolve v0", err)

	testutil.FailErr(t, "trunk v1", store.Record(ctx, RecordInput{
		RecordLocation: RecordLocation{RootID: "r1", Path: "src/shared.go", EntryKind: EntryKindFile},
		ProjectID:      "p1", BranchID: sourcebranch.Trunk, Op: api.SourceChangeOpWrite,
		Origin: api.SourceChangeOriginUser, Before: []byte("trunk-v0\n"), After: []byte("trunk-v1\n"), TS: now.Add(time.Second),
	}))
	v1, err := store.History.ResolveHead(ctx, "p1", sourcebranch.Trunk, "r1", "src/shared.go")
	testutil.FailErr(t, "resolve v1", err)

	// 2. Capture the worker's actual frozen baseline manifest at v1.
	_, err = store.sqlDB.ExecContext(ctx, `INSERT INTO worker_jobs(id, project_id, agent_type, prompt, brief, created_at) VALUES('job-pristine', 'p1', 'implementer', 'work', 'work', ?)`, now.Format(time.RFC3339))
	testutil.FailErr(t, "seed worker job", err)
	testutil.FailErr(t, "mkdir src", os.MkdirAll(filepath.Join(branchRoot, "src"), 0o755))
	testutil.FailErr(t, "write baseline file", os.WriteFile(filepath.Join(branchRoot, "src", "shared.go"), []byte("trunk-v1\n"), 0o644))
	baselinePath, err := store.Baselines.Capture(ctx, "job-pristine", workspacebaseline.Branch(roots, branchRoot))
	testutil.FailErr(t, "capture worker baseline", err)

	workerBranch, err := sourcebranch.FromKindAndJob(api.SourceWorkspaceKindWorker, "job-pristine")
	testutil.FailErr(t, "worker branch", err)

	// 3. Trunk commits post-fork v2 on src/shared.go AND creates src/trunk_only.go
	// BEFORE the worker has recorded any local mutation.
	testutil.FailErr(t, "trunk v2 post-fork", store.Record(ctx, RecordInput{
		RecordLocation: RecordLocation{RootID: "r1", Path: "src/shared.go", EntryKind: EntryKindFile},
		ProjectID:      "p1", BranchID: sourcebranch.Trunk, Op: api.SourceChangeOpWrite,
		Origin: api.SourceChangeOriginUser, Before: []byte("trunk-v1\n"), After: []byte("trunk-v2-post-fork\n"), TS: now.Add(2 * time.Second),
	}))
	v2, err := store.History.ResolveHead(ctx, "p1", sourcebranch.Trunk, "r1", "src/shared.go")
	testutil.FailErr(t, "resolve v2", err)

	testutil.FailErr(t, "trunk post-fork file", store.Record(ctx, RecordInput{
		RecordLocation: RecordLocation{RootID: "r1", Path: "src/trunk_only.go", EntryKind: EntryKindFile},
		ProjectID:      "p1", BranchID: sourcebranch.Trunk, Op: api.SourceChangeOpCreate,
		Origin: api.SourceChangeOriginUser, After: []byte("post-fork-only\n"), TS: now.Add(3 * time.Second),
	}))
	trunkOnly, err := store.History.ResolveHead(ctx, "p1", sourcebranch.Trunk, "r1", "src/trunk_only.go")
	testutil.FailErr(t, "resolve trunk_only", err)

	check := func(name, path, versionID, bp string, want bool) {
		t.Helper()
		got, err := store.History.IsVersionVisibleOnBranch(ctx, "p1", workerBranch, "r1", path, versionID, bp, roots)
		testutil.FailErr(t, name, err)
		if got != want {
			t.Fatalf("%s: got visible=%v want %v", name, got, want)
		}
	}

	// 4. Pristine worker (0 local versions):
	//    - With frozen baseline: sees baseline v1 and authorized ancestor v0,
	//      withholds post-fork trunk edit v2 and post-fork file trunk_only.go.
	check("pristine baseline v1", "src/shared.go", v1.VersionID, baselinePath, true)
	check("pristine authorized ancestor v0", "src/shared.go", v0.VersionID, baselinePath, true)
	check("pristine post-fork trunk edit v2", "src/shared.go", v2.VersionID, baselinePath, false)
	check("pristine post-fork file", "src/trunk_only.go", trunkOnly.VersionID, baselinePath, false)
	//    - Without baseline: withholds everything (never falls back to MIN(seq)).
	check("no-baseline v1 withheld", "src/shared.go", v1.VersionID, "", false)
	check("no-baseline v0 withheld", "src/shared.go", v0.VersionID, "", false)

	// 5. Worker makes its first local mutation on a different file AFTER v2.
	//    v2 (edited on trunk between fork and first local mutation) MUST stay withheld!
	testutil.FailErr(t, "worker first local mutation", store.Record(ctx, RecordInput{
		RecordLocation: RecordLocation{RootID: "r1", Path: "src/worker_local.go", EntryKind: EntryKindFile},
		ProjectID:      "p1", BranchID: workerBranch, Op: api.SourceChangeOpCreate,
		Origin: api.SourceChangeOriginAgent, SessionID: "sW", JobID: "job-pristine",
		After: []byte("local\n"), TS: now.Add(4 * time.Second),
	}))
	check("after-first-mutation baseline v1", "src/shared.go", v1.VersionID, baselinePath, true)
	check("after-first-mutation ancestor v0", "src/shared.go", v0.VersionID, baselinePath, true)
	check("after-first-mutation trunk edit before first local write v2", "src/shared.go", v2.VersionID, baselinePath, false)

	// 6. After pruning the baseline anchor version v1 from source_versions,
	//    lineage from the frozen baseline to v0 can no longer be proved -> withheld!
	_, err = store.sqlDB.ExecContext(ctx, `UPDATE source_versions SET parent_version_id = NULL WHERE parent_version_id = ?`, v1.VersionID)
	testutil.FailErr(t, "clear parent refs before pruning v1", err)
	_, err = store.sqlDB.ExecContext(ctx, `DELETE FROM source_effects WHERE before_version_id = ? OR after_version_id = ?`, v1.VersionID, v1.VersionID)
	testutil.FailErr(t, "delete effects referencing v1", err)
	_, err = store.sqlDB.ExecContext(ctx, `DELETE FROM source_versions WHERE id = ?`, v1.VersionID)
	testutil.FailErr(t, "prune baseline anchor v1", err)

	check("after pruning anchor v1, ancestor v0 withheld", "src/shared.go", v0.VersionID, baselinePath, false)
	check("after pruning anchor v1, post-fork v2 still withheld", "src/shared.go", v2.VersionID, baselinePath, false)
}
