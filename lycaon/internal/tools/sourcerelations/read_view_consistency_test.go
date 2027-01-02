package sourcerelations_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/sourcebranch"
	"github.com/lycaon/lycaon/internal/sourceledger"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/sourcerelations"
	"github.com/lycaon/lycaon/pkg/api"
)

type observedHistory struct {
	*sourceledger.History
	opened func(*sourceledger.ReadView) error
}

func (h observedHistory) OpenReadView(ctx context.Context) (*sourceledger.ReadView, error) {
	view, err := h.History.OpenReadView(ctx)
	if err != nil {
		return nil, err
	}
	if err := h.opened(view); err != nil {
		return nil, errors.Join(err, view.Close())
	}
	return view, nil
}

func TestAllFourRelationsReadOneConsistentStateAcrossConcurrentTwoFileChange(t *testing.T) {
	for _, relation := range []string{"source_lines", "source_files", "source_changes", "source_diff"} {
		t.Run(relation, func(t *testing.T) {
			store, _, _, tctx := newLedgerFixture(t)
			ctx := t.Context()
			at := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)

			_, err := store.Checkpoints.CreateStructuralCheckpoint(ctx, sourceledger.StructuralCheckpointInput{
				ProjectID: "p1", Kind: sourceledger.CheckpointTurn, Label: "Turn start", SessionID: "s1", Turn: 1,
			})
			testutil.FailErr(t, "create session checkpoint", err)

			testutil.FailErr(t, "seed v1 for a.txt and b.txt", store.RecordBatch(ctx, []sourceledger.RecordInput{
				{
					RecordLocation: sourceledger.RecordLocation{RootID: "r1", Path: "a.txt", EntryKind: sourceledger.EntryKindFile},
					ProjectID:      "p1",
					Op:             api.SourceChangeOpCreate,
					Origin:         api.SourceChangeOriginUser,
					SessionID:      "s1",
					Turn:           1,
					OperationID:    "op-v1",
					After:          []byte("a-v1\n"),
					TS:             at,
				},
				{
					RecordLocation: sourceledger.RecordLocation{RootID: "r1", Path: "b.txt", EntryKind: sourceledger.EntryKindFile},
					ProjectID:      "p1",
					Op:             api.SourceChangeOpCreate,
					Origin:         api.SourceChangeOriginUser,
					SessionID:      "s1",
					Turn:           1,
					OperationID:    "op-v1",
					After:          []byte("b-v1\n"),
					TS:             at,
				},
			}))

			testutil.FailErr(t, "write v1 a.txt", os.WriteFile(filepath.Join(tctx.Source.Roots[0].Path, "a.txt"), []byte("a-v1\n"), 0o644))
			testutil.FailErr(t, "write v1 b.txt", os.WriteFile(filepath.Join(tctx.Source.Roots[0].Path, "b.txt"), []byte("b-v1\n"), 0o644))

			var fired atomic.Bool
			commitTwoFileUpdate := func(view *sourceledger.ReadView) error {
				if !fired.CompareAndSwap(false, true) {
					return nil
				}
				// SQLite chooses a snapshot on the first read of a deferred transaction.
				if _, err := view.History.ResolveHead(ctx, "p1", sourcebranch.Trunk, "r1", "a.txt"); err != nil {
					return err
				}
				return store.RecordBatch(ctx, []sourceledger.RecordInput{
					{
						RecordLocation: sourceledger.RecordLocation{RootID: "r1", Path: "a.txt", EntryKind: sourceledger.EntryKindFile},
						ProjectID:      "p1",
						Op:             api.SourceChangeOpWrite,
						Origin:         api.SourceChangeOriginAgent,
						SessionID:      "s1",
						Turn:           2,
						OperationID:    "op-v2",
						Before:         []byte("a-v1\n"),
						After:          []byte("a-v1\na-v2\n"),
						TS:             at.Add(time.Second),
					},
					{
						RecordLocation: sourceledger.RecordLocation{RootID: "r1", Path: "b.txt", EntryKind: sourceledger.EntryKindFile},
						ProjectID:      "p1",
						Op:             api.SourceChangeOpWrite,
						Origin:         api.SourceChangeOriginAgent,
						SessionID:      "s1",
						Turn:           2,
						OperationID:    "op-v2",
						Before:         []byte("b-v1\n"),
						After:          []byte("b-v1\nb-v2\n"),
						TS:             at.Add(time.Second),
					},
				})
			}

			history := tctx.Source.History
			history.Files = observedHistory{History: store.History, opened: commitTwoFileUpdate}
			readers := &recordrelations.Readers{}
			sourcerelations.BindRoot(readers, sourcerelations.RootConfig{
				ProjectID:    "p1",
				SessionID:    "s1",
				Root:         tctx.Source.Roots[0],
				AllRoots:     tctx.Source.Roots,
				Branch:       sourcebranch.Trunk,
				History:      history,
				Readable:     everyPath,
				SettleBudget: time.Millisecond,
			})

			assertRelationConsistentState(t, ctx, readers, relation, tctx.Source.Roots[0].Path, &fired)
		})
	}
}

func assertSnapshotLines(t *testing.T, rows []recordrelations.SourceLinesRow, gaps []recordrelations.Incomplete, updated bool) {
	t.Helper()
	type line struct {
		path   string
		number int64
	}
	want := map[line]string{}
	for _, path := range []string{"a.txt", "b.txt"} {
		want[line{path, 1}] = string(sourceledger.ActorUser)
		if updated {
			want[line{path, 2}] = string(sourceledger.ActorYou)
		}
	}
	if len(gaps) != 0 || len(rows) != len(want) {
		t.Fatalf("SourceLines rows = %+v, gaps = %+v, want %+v without gaps", rows, gaps, want)
	}
	for _, row := range rows {
		key := line{row.Path, row.StartLine}
		actor, ok := want[key]
		if !ok || row.EndLine != row.StartLine || row.Actor != actor {
			t.Fatalf("unexpected SourceLines row %+v, remaining lines %+v", row, want)
		}
		delete(want, key)
	}
}

func assertRelationConsistentState(
	t *testing.T,
	ctx context.Context,
	readers *recordrelations.Readers,
	relation string,
	rootPath string,
	fired *atomic.Bool,
) {
	t.Helper()
	switch relation {
	case "source_lines":
		rows, gaps, err := readers.SourceLines(ctx, recordrelations.Request{})
		testutil.FailErr(t, "SourceLines", err)
		if !fired.Load() {
			t.Fatal("two-file update did not run")
		}
		assertSnapshotLines(t, rows, gaps, false)
		afterRows, afterGaps, err := readers.SourceLines(ctx, recordrelations.Request{})
		testutil.FailErr(t, "SourceLines after update", err)
		assertSnapshotLines(t, afterRows, afterGaps, true)

	case "source_files":
		rows, gaps, err := readers.SourceFiles(ctx, recordrelations.Request{})
		testutil.FailErr(t, "SourceFiles", err)
		if len(gaps) != 0 {
			t.Fatalf("SourceFiles gaps = %+v, want none", gaps)
		}
		if !fired.Load() {
			t.Fatal("two-file update did not run")
		}
		if len(rows) != 2 {
			t.Fatalf("SourceFiles rows = %+v, want 2 files", rows)
		}
		v1Heads := make(map[string]string, len(rows))
		for _, r := range rows {
			if _, seen := v1Heads[r.Path]; seen || (r.Path != "a.txt" && r.Path != "b.txt") {
				t.Fatalf("unexpected or duplicate SourceFiles path %q", r.Path)
			}
			if r.ChangeCount != 1 || r.LastActor == nil || *r.LastActor != string(sourceledger.ActorUser) {
				t.Fatalf("SourceFiles mixed state row = %+v, want consistent v1 count=1 actor=user", r)
			}
			if r.HeadVersionId == nil || r.CurrentVersionId == nil || *r.HeadVersionId != *r.CurrentVersionId {
				t.Fatalf("SourceFiles torn head/current version on %s: head=%v current=%v", r.Path, r.HeadVersionId, r.CurrentVersionId)
			}
			v1Heads[r.Path] = *r.HeadVersionId
		}
		afterRows, afterGaps, err := readers.SourceFiles(ctx, recordrelations.Request{})
		testutil.FailErr(t, "SourceFiles after update", err)
		if len(afterGaps) != 0 || len(afterRows) != len(v1Heads) {
			t.Fatalf("SourceFiles after update = %+v, gaps = %+v, want both files without gaps", afterRows, afterGaps)
		}
		for _, r := range afterRows {
			previous, ok := v1Heads[r.Path]
			if !ok {
				t.Fatalf("unexpected or duplicate SourceFiles path after update %q", r.Path)
			}
			delete(v1Heads, r.Path)
			if r.ChangeCount != 2 || r.LastActor == nil || *r.LastActor != string(sourceledger.ActorYou) {
				t.Fatalf("SourceFiles after update row = %+v, want count=2 actor=you", r)
			}
			if r.HeadVersionId == nil || r.CurrentVersionId == nil || *r.HeadVersionId != *r.CurrentVersionId || *r.HeadVersionId == previous {
				t.Fatalf("SourceFiles after update head/current on %s: head=%v current=%v v1=%s", r.Path, r.HeadVersionId, r.CurrentVersionId, previous)
			}
		}

	case "source_changes":
		rows, gaps, err := readers.SourceChanges(ctx, recordrelations.Request{})
		testutil.FailErr(t, "SourceChanges", err)
		if len(gaps) != 0 {
			t.Fatalf("SourceChanges gaps = %+v, want none", gaps)
		}
		if !fired.Load() {
			t.Fatal("two-file update did not run")
		}
		if len(rows) != 2 {
			t.Fatalf("SourceChanges rows = %d, want 2 v1 effects", len(rows))
		}
		for _, r := range rows {
			if r.Actor != string(sourceledger.ActorUser) {
				t.Fatalf("SourceChanges mixed state row = %+v, want user", r)
			}
		}
		afterRows, afterGaps, err := readers.SourceChanges(ctx, recordrelations.Request{})
		testutil.FailErr(t, "SourceChanges after update", err)
		if len(afterGaps) != 0 || len(afterRows) != 4 {
			t.Fatalf("SourceChanges after update = %d, gaps = %+v, want 4 without gaps", len(afterRows), afterGaps)
		}

	case "source_diff":
		rows, gaps, err := readers.SourceDiff(ctx, recordrelations.Request{
			Equal: map[string]any{
				"path":            "a.txt",
				"base_version_id": sourcerelations.VersionSelectorBaseline,
				"head_version_id": sourcerelations.VersionSelectorHead,
			},
		})
		testutil.FailErr(t, "SourceDiff", err)
		if len(gaps) != 0 {
			t.Fatalf("SourceDiff gaps = %+v, want none", gaps)
		}
		if !fired.Load() {
			t.Fatal("two-file update did not run")
		}
		if len(rows) != 1 || rows[0].Text != "a-v1" || rows[0].Actor == nil || *rows[0].Actor != string(sourceledger.ActorUser) {
			t.Fatalf("SourceDiff rows = %+v, want single v1 user line", rows)
		}
		testutil.FailErr(t, "write v2 a.txt", os.WriteFile(filepath.Join(rootPath, "a.txt"), []byte("a-v1\na-v2\n"), 0o644))
		afterRows, afterGaps, err := readers.SourceDiff(ctx, recordrelations.Request{
			Equal: map[string]any{
				"path":            "a.txt",
				"base_version_id": sourcerelations.VersionSelectorBaseline,
				"head_version_id": sourcerelations.VersionSelectorHead,
			},
		})
		testutil.FailErr(t, "SourceDiff after update", err)
		if len(afterGaps) != 0 || len(afterRows) != 2 || afterRows[1].Text != "a-v2" {
			t.Fatalf("SourceDiff after update = %+v, gaps = %+v, want 2 lines ending with a-v2 without gaps", afterRows, afterGaps)
		}
	}
}

type scriptedWindows struct {
	fn func() []sourceledger.SessionWindow
}

func (w *scriptedWindows) OpenSessionWindows(string, string) []sourceledger.SessionWindow {
	return w.fn()
}

func TestReadViewOpensAfterSettleNotWhileWaiting(t *testing.T) {
	store, _, _, tctx := newLedgerFixture(t)
	ctx := t.Context()

	settledCh := make(chan struct{})
	var settledDone atomic.Bool
	var opened atomic.Bool
	var calls atomic.Int32

	win := &scriptedWindows{
		fn: func() []sourceledger.SessionWindow {
			if calls.Add(1) == 1 {
				go func() {
					settledDone.Store(true)
					close(settledCh)
				}()
				return []sourceledger.SessionWindow{{ID: "w-closing", Closing: true, Settled: settledCh}}
			}
			return nil
		},
	}

	history := tctx.Source.History
	history.Windows = win
	history.Files = observedHistory{History: store.History, opened: func(*sourceledger.ReadView) error {
		if !settledDone.Load() {
			return errors.New("read view opened before settle completed")
		}
		opened.Store(true)
		return nil
	}}

	readers := &recordrelations.Readers{}
	sourcerelations.BindRoot(readers, sourcerelations.RootConfig{
		ProjectID:    "p1",
		SessionID:    "s1",
		Root:         tctx.Source.Roots[0],
		AllRoots:     tctx.Source.Roots,
		Branch:       sourcebranch.Trunk,
		History:      history,
		Readable:     everyPath,
		SettleBudget: time.Second,
	})

	_, _, err := readers.SourceLines(ctx, recordrelations.Request{})
	testutil.FailErr(t, "SourceLines", err)
	if !opened.Load() {
		t.Fatal("did not open a read view")
	}
}

func TestSourceDiffMatchesExactPathWithoutTrimming(t *testing.T) {
	store, _, _, tctx := newLedgerFixture(t)
	ctx := t.Context()
	at := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)

	_, err := store.Checkpoints.CreateStructuralCheckpoint(ctx, sourceledger.StructuralCheckpointInput{
		ProjectID: "p1", Kind: sourceledger.CheckpointTurn, Label: "Turn start", SessionID: "s1", Turn: 1,
	})
	testutil.FailErr(t, "create session checkpoint", err)

	testutil.FailErr(t, "record x.txt", store.Record(ctx, sourceledger.RecordInput{
		RecordLocation: sourceledger.RecordLocation{RootID: "r1", Path: "x.txt", EntryKind: sourceledger.EntryKindFile},
		ProjectID:      "p1",
		Op:             api.SourceChangeOpCreate,
		Origin:         api.SourceChangeOriginUser,
		SessionID:      "s1",
		Turn:           1,
		After:          []byte("hello\n"),
		TS:             at,
	}))

	readers := &recordrelations.Readers{}
	sourcerelations.BindRoot(readers, sourcerelations.RootConfig{
		ProjectID:    "p1",
		SessionID:    "s1",
		Root:         tctx.Source.Roots[0],
		AllRoots:     tctx.Source.Roots,
		Branch:       sourcebranch.Trunk,
		History:      tctx.Source.History,
		Readable:     everyPath,
		SettleBudget: time.Millisecond,
	})

	rows, gaps, err := readers.SourceDiff(ctx, recordrelations.Request{
		Equal: map[string]any{
			"path":            "x.txt ",
			"base_version_id": sourcerelations.VersionSelectorBaseline,
			"head_version_id": sourcerelations.VersionSelectorHead,
		},
	})
	testutil.FailErr(t, "SourceDiff trailing space", err)
	if len(rows) != 0 {
		t.Fatalf("SourceDiff('x.txt ') returned rows %+v, want none (must not trim path)", rows)
	}
	if len(gaps) != 1 || gaps[0].Reason != recordrelations.ReasonUnrecordedHistory || gaps[0].Subject != "x.txt " {
		t.Fatalf("SourceDiff('x.txt ') gaps = %+v, want unrecorded gap for exact path 'x.txt '", gaps)
	}
}

func TestMaterializeVersionFileReturnsSourceBranchError(t *testing.T) {
	_, _, outputDir, tctx := newLedgerFixture(t)
	ctx := t.Context()

	allowAll := staticBoundary{profileOK: true, reach: recordrelations.Reach{Kinds: recordrelations.AllKinds()}}
	auth := sourcerelations.ResolveVersionAuthority(ctx, allowAll, tctx)

	// Worker workspace with empty WorkerJobID makes SourceBranch return a real error.
	badBranchCtx := tctx
	badBranchCtx.Source.SourceWorkspaceKind = api.SourceWorkspaceKindWorker
	badBranchCtx.Identity.WorkerJobID = ""

	_, _, err := sourcerelations.MaterializeVersionFile(ctx, badBranchCtx, auth, outputDir, "versions/head/app/a.txt")
	if err == nil {
		t.Fatal("MaterializeVersionFile succeeded with invalid worker branch, want error")
	}
	if errors.Is(err, os.ErrNotExist) {
		t.Fatalf("MaterializeVersionFile turned SourceBranch error into os.ErrNotExist: %v", err)
	}

	// Hidden root still returns os.ErrNotExist.
	_, _, hiddenErr := sourcerelations.MaterializeVersionFile(ctx, badBranchCtx, auth, outputDir, "versions/head/unknown-root/a.txt")
	if !errors.Is(hiddenErr, os.ErrNotExist) {
		t.Fatalf("hidden root error = %v, want os.ErrNotExist", hiddenErr)
	}
}

type wrappedNoReadView struct {
	tools.SourceFileHistory
}

func TestUnsupportedReadViewReturnsError(t *testing.T) {
	store, _, outputDir, tctx := newLedgerFixture(t)
	ctx := t.Context()

	history := tctx.Source.History
	history.Files = wrappedNoReadView{SourceFileHistory: store.History}

	readers := &recordrelations.Readers{}
	sourcerelations.BindRoot(readers, sourcerelations.RootConfig{
		ProjectID:    "p1",
		SessionID:    "s1",
		Root:         tctx.Source.Roots[0],
		AllRoots:     tctx.Source.Roots,
		Branch:       sourcebranch.Trunk,
		History:      history,
		Readable:     everyPath,
		SettleBudget: time.Millisecond,
	})

	if _, _, err := readers.SourceLines(ctx, recordrelations.Request{}); !errors.Is(err, tools.ErrReadViewUnsupported) {
		t.Fatalf("SourceLines error = %v, want ErrReadViewUnsupported", err)
	}
	if _, _, err := readers.SourceFiles(ctx, recordrelations.Request{}); !errors.Is(err, tools.ErrReadViewUnsupported) {
		t.Fatalf("SourceFiles error = %v, want ErrReadViewUnsupported", err)
	}
	if _, _, err := readers.SourceChanges(ctx, recordrelations.Request{}); !errors.Is(err, tools.ErrReadViewUnsupported) {
		t.Fatalf("SourceChanges error = %v, want ErrReadViewUnsupported", err)
	}
	if _, _, err := readers.SourceDiff(ctx, recordrelations.Request{Equal: map[string]any{"path": "a.txt"}}); !errors.Is(err, tools.ErrReadViewUnsupported) {
		t.Fatalf("SourceDiff error = %v, want ErrReadViewUnsupported", err)
	}

	allowAll := staticBoundary{profileOK: true, reach: recordrelations.Reach{Kinds: recordrelations.AllKinds()}}
	tctx.Source.History = history
	auth := sourcerelations.ResolveVersionAuthority(ctx, allowAll, tctx)
	if _, _, err := sourcerelations.MaterializeVersionFile(ctx, tctx, auth, outputDir, "versions/head/app/a.txt"); !errors.Is(err, tools.ErrReadViewUnsupported) {
		t.Fatalf("MaterializeVersionFile error = %v, want ErrReadViewUnsupported", err)
	}
}
