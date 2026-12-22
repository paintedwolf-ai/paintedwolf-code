package sourceledger

import (
	"errors"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/sourcebranch"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestSourceChangesOrderAndReplayAcrossRoots(t *testing.T) {
	store, sqlDB := newTestStore(t)
	ctx := t.Context()
	seedProject(t, sqlDB, "p1")
	now := time.Date(2026, 12, 22, 1, 0, 0, 0, time.UTC)

	testutil.FailErr(t, "create r1", store.Record(ctx, RecordInput{
		RecordLocation: RecordLocation{RootID: "r1", Path: "a.go", EntryKind: EntryKindFile},
		ProjectID:      "p1", Op: api.SourceChangeOpCreate, Origin: api.SourceChangeOriginAgent,
		SessionID: "s1", After: []byte("package a\n"), TS: now,
	}))
	testutil.FailErr(t, "create r2", store.Record(ctx, RecordInput{
		RecordLocation: RecordLocation{RootID: "r2", Path: "b.go", EntryKind: EntryKindFile},
		ProjectID:      "p1", Op: api.SourceChangeOpCreate, Origin: api.SourceChangeOriginUser,
		After: []byte("package b\n"), TS: now.Add(time.Second),
	}))
	testutil.FailErr(t, "rename r1", store.Record(ctx, RecordInput{
		RecordLocation: RecordLocation{RootID: "r1", Path: "a_moved.go", FromRootID: "r1", FromPath: "a.go", EntryKind: EntryKindFile},
		ProjectID:      "p1", Op: api.SourceChangeOpRename, Origin: api.SourceChangeOriginAgent,
		SessionID: "s1", Before: []byte("package a\n"), After: []byte("package a\n"), TS: now.Add(2 * time.Second),
	}))

	snap1, err := store.History.QueryRootEffects(ctx, "p1", sourcebranch.Trunk, "r1", "", 0, 100)
	testutil.FailErr(t, "query r1", err)
	snap2, err := store.History.QueryRootEffects(ctx, "p1", sourcebranch.Trunk, "r2", "", 0, 100)
	testutil.FailErr(t, "query r2", err)

	if snap1.Epoch == "" || snap1.Epoch != snap2.Epoch {
		t.Fatalf("expected shared non-empty project epoch, got r1=%q r2=%q", snap1.Epoch, snap2.Epoch)
	}
	if len(snap1.Effects) != 2 || len(snap2.Effects) != 1 {
		t.Fatalf("expected 2 effects on r1 and 1 on r2, got %d and %d", len(snap1.Effects), len(snap2.Effects))
	}
	// Shared project ordinal orders r1[0] < r2[0] < r1[1] (never a per-root counter).
	if !(snap1.Effects[0].Ordinal < snap2.Effects[0].Ordinal && snap2.Effects[0].Ordinal < snap1.Effects[1].Ordinal) {
		t.Fatalf("expected interleaved project ordinals r1[0] < r2[0] < r1[1], got %d, %d, %d",
			snap1.Effects[0].Ordinal, snap2.Effects[0].Ordinal, snap1.Effects[1].Ordinal)
	}
	// Move is one row with from_path.
	moveRow := snap1.Effects[1]
	if moveRow.Op != api.SourceChangeOpRename || moveRow.FromPath != "a.go" || moveRow.Path != "a_moved.go" {
		t.Fatalf("expected single rename row from a.go -> a_moved.go, got %+v", moveRow)
	}
	// Replay seq > first returns only the later change, in seq order.
	replay, err := store.History.QueryRootEffects(ctx, "p1", sourcebranch.Trunk, "r1", snap1.Epoch, snap1.Effects[0].Ordinal, 100)
	testutil.FailErr(t, "replay r1", err)
	if len(replay.Effects) != 1 || replay.Effects[0].Ordinal != moveRow.Ordinal {
		t.Fatalf("expected replay to return only move ordinal %d, got %+v", moveRow.Ordinal, replay.Effects)
	}
}

func TestSourceChangesResetDetectsLowerSortingEpoch(t *testing.T) {
	store, sqlDB := newTestStore(t)
	ctx := t.Context()
	seedProject(t, sqlDB, "p1")
	now := time.Date(2026, 12, 22, 1, 0, 0, 0, time.UTC)

	// Seed an initial epoch that sorts lexicographically high.
	_, err := store.resetSourceHistory(ctx, "p1", "ffff-epoch-high")
	testutil.FailErr(t, "seed high epoch", err)
	testutil.FailErr(t, "create before reset", store.Record(ctx, RecordInput{
		RecordLocation: RecordLocation{RootID: "r1", Path: "a.go", EntryKind: EntryKindFile},
		ProjectID:      "p1", Op: api.SourceChangeOpCreate, Origin: api.SourceChangeOriginAgent,
		SessionID: "s1", After: []byte("v1\n"), TS: now,
	}))
	beforeSnap, err := store.History.QueryRootEffects(ctx, "p1", sourcebranch.Trunk, "r1", "", 0, 100)
	testutil.FailErr(t, "query before reset", err)
	if beforeSnap.Epoch != "ffff-epoch-high" || len(beforeSnap.Effects) != 1 {
		t.Fatalf("unexpected pre-reset snapshot: %+v", beforeSnap)
	}
	heldSeq := beforeSnap.Effects[0].Ordinal

	// Reset to an opaque epoch that sorts lexicographically LOWER than the old one.
	newEpoch, err := store.resetSourceHistory(ctx, "p1", "0000-epoch-low")
	testutil.FailErr(t, "reset to lower epoch", err)
	if newEpoch == beforeSnap.Epoch {
		t.Fatalf("expected distinct epoch after reset")
	}
	if !(newEpoch < beforeSnap.Epoch) {
		t.Fatalf("test fixture requires lower-sorting new epoch: %q vs %q", newEpoch, beforeSnap.Epoch)
	}
	testutil.FailErr(t, "create after reset", store.Record(ctx, RecordInput{
		RecordLocation: RecordLocation{RootID: "r1", Path: "b.go", EntryKind: EntryKindFile},
		ProjectID:      "p1", Op: api.SourceChangeOpCreate, Origin: api.SourceChangeOriginAgent,
		SessionID: "s1", After: []byte("v2\n"), TS: now.Add(time.Second),
	}))

	// Reader holding the old (epoch, seq) must detect the reset before filtering by heldSeq.
	_, err = store.History.QueryRootEffects(ctx, "p1", sourcebranch.Trunk, "r1", beforeSnap.Epoch, heldSeq, 100)
	var resetErr *ResetCursorError
	if !errors.As(err, &resetErr) {
		t.Fatalf("expected ResetCursorError on epoch mismatch, got %v", err)
	}
	if resetErr.HeldEpoch != beforeSnap.Epoch || resetErr.CurrentEpoch != newEpoch {
		t.Fatalf("unexpected ResetCursorError fields: %+v", resetErr)
	}
}

func TestSourceChangesOneSnapshotDuringPostCommitPause(t *testing.T) {
	store, sqlDB := newTestStore(t)
	ctx := t.Context()
	seedProject(t, sqlDB, "p1")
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

	// Wait until the ledger write transaction has committed, while post-commit wake is paused.
	<-committed
	snap, err := store.History.QueryRootEffects(ctx, "p1", sourcebranch.Trunk, "r1", "", 0, 100)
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

func TestSourceChangesParityClassesSingleRowEach(t *testing.T) {
	store, sqlDB := newTestStore(t)
	ctx := t.Context()
	seedProject(t, sqlDB, "p1")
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
			Origin: api.SourceChangeOriginExternal, Before: []byte("v2\n"), After: []byte("v2\n"), TS: now.Add(2 * time.Second),
		},
		{
			RecordLocation: RecordLocation{RootID: "r1", Path: "p2.txt", FromRootID: "r1", FromPath: "p.txt", EntryKind: EntryKindFile},
			ProjectID:      "p1", Op: api.SourceChangeOpRename, Origin: api.SourceChangeOriginExternal,
			Before: []byte("v2\n"), After: []byte("v2\n"), TS: now.Add(3 * time.Second),
		},
		{
			RecordLocation: RecordLocation{RootID: "r1", Path: "link.txt", EntryKind: EntryKindLink},
			ProjectID:      "p1", Op: api.SourceChangeOpCreate, Origin: api.SourceChangeOriginExternal,
			After: []byte("target.txt"), TS: now.Add(4 * time.Second),
		},
		{
			RecordLocation: RecordLocation{RootID: "r1", Path: "p2.txt", EntryKind: EntryKindFile},
			ProjectID:      "p1", Op: api.SourceChangeOpDelete, Origin: api.SourceChangeOriginExternal,
			Before: []byte("v2\n"), TS: now.Add(5 * time.Second),
		},
	}
	for i, in := range inputs {
		testutil.FailErr(t, "record parity class", store.Record(ctx, in))
		_ = i
	}

	snap, err := store.History.QueryRootEffects(ctx, "p1", sourcebranch.Trunk, "r1", "", 0, 100)
	testutil.FailErr(t, "query parity effects", err)

	wantClasses := []string{
		ChangeClassCreate,
		ChangeClassEdit,
		ChangeClassPermissionChange,
		ChangeClassRename,
		ChangeClassSymlinkReplace,
		ChangeClassDelete,
	}
	if len(snap.Effects) != len(wantClasses) {
		t.Fatalf("expected %d rows (one per change), got %d", len(wantClasses), len(snap.Effects))
	}
	for i, want := range wantClasses {
		if snap.Effects[i].ChangeClass != want {
			t.Fatalf("row %d: got change_class=%q want %q", i, snap.Effects[i].ChangeClass, want)
		}
	}
}
