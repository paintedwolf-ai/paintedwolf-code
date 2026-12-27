package sourcerelations_test

import (
	"context"
	"errors"
	"os"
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

			var fired atomic.Bool
			commitTwoFileUpdate := func() {
				if !fired.CompareAndSwap(false, true) {
					return
				}
				err := store.RecordBatch(ctx, []sourceledger.RecordInput{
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
				if err != nil {
					t.Errorf("concurrent two-file update: %v", err)
				}
			}

			readers := &recordrelations.Readers{}
			sourcerelations.BindRoot(readers, sourcerelations.RootConfig{
				ProjectID: "p1",
				SessionID: "s1",
				Root:      tctx.Source.Roots[0],
				AllRoots:  tctx.Source.Roots,
				Branch:    sourcebranch.Trunk,
				History:   tctx.Source.History,
				Readable: func(context.Context) (func(string) bool, error) {
					commitTwoFileUpdate()
					return func(string) bool { return true }, nil
				},
				SettleBudget: time.Millisecond,
			})

			assertRelationConsistentState(t, ctx, readers, relation, &fired)
		})
	}
}

func assertRelationConsistentState(
	t *testing.T,
	ctx context.Context,
	readers *recordrelations.Readers,
	relation string,
	fired *atomic.Bool,
) {
	t.Helper()
	switch relation {
	case "source_lines":
		rows, gaps, err := readers.SourceLines(ctx, recordrelations.Request{})
		testutil.FailErr(t, "SourceLines", err)
		if len(gaps) != 0 {
			t.Fatalf("SourceLines gaps = %+v, want none", gaps)
		}
		if !fired.Load() {
			t.Fatal("concurrent update hook did not fire")
		}
		if len(rows) != 2 {
			t.Fatalf("SourceLines rows = %+v, want 2 v1 rows (one per file)", rows)
		}
		for _, r := range rows {
			if r.Actor != string(sourceledger.ActorUser) || r.StartLine != 1 || r.EndLine != 1 {
				t.Fatalf("SourceLines mixed state row = %+v, want consistent v1 user line 1..1", r)
			}
		}
		afterRows, _, err := readers.SourceLines(ctx, recordrelations.Request{})
		testutil.FailErr(t, "SourceLines after update", err)
		if len(afterRows) != 4 {
			t.Fatalf("SourceLines after update = %d rows, want 4", len(afterRows))
		}

	case "source_files":
		rows, gaps, err := readers.SourceFiles(ctx, recordrelations.Request{})
		testutil.FailErr(t, "SourceFiles", err)
		if len(gaps) != 0 {
			t.Fatalf("SourceFiles gaps = %+v, want none", gaps)
		}
		if !fired.Load() {
			t.Fatal("concurrent update hook did not fire")
		}
		if len(rows) != 2 {
			t.Fatalf("SourceFiles rows = %+v, want 2 files", rows)
		}
		v1Heads := make(map[string]string, len(rows))
		for _, r := range rows {
			if r.ChangeCount != 1 || r.LastActor == nil || *r.LastActor != string(sourceledger.ActorUser) {
				t.Fatalf("SourceFiles mixed state row = %+v, want consistent v1 count=1 actor=user", r)
			}
			if r.HeadVersionId == nil || r.CurrentVersionId == nil || *r.HeadVersionId != *r.CurrentVersionId {
				t.Fatalf("SourceFiles torn head/current version on %s: head=%v current=%v", r.Path, r.HeadVersionId, r.CurrentVersionId)
			}
			v1Heads[r.Path] = *r.HeadVersionId
		}
		afterRows, _, err := readers.SourceFiles(ctx, recordrelations.Request{})
		testutil.FailErr(t, "SourceFiles after update", err)
		for _, r := range afterRows {
			if r.ChangeCount != 2 || r.LastActor == nil || *r.LastActor != string(sourceledger.ActorYou) {
				t.Fatalf("SourceFiles after update row = %+v, want count=2 actor=you", r)
			}
			if r.HeadVersionId == nil || r.CurrentVersionId == nil || *r.HeadVersionId != *r.CurrentVersionId || *r.HeadVersionId == v1Heads[r.Path] {
				t.Fatalf("SourceFiles after update head/current on %s: head=%v current=%v v1=%s", r.Path, r.HeadVersionId, r.CurrentVersionId, v1Heads[r.Path])
			}
		}

	case "source_changes":
		rows, gaps, err := readers.SourceChanges(ctx, recordrelations.Request{})
		testutil.FailErr(t, "SourceChanges", err)
		if len(gaps) != 0 {
			t.Fatalf("SourceChanges gaps = %+v, want none", gaps)
		}
		if !fired.Load() {
			t.Fatal("concurrent update hook did not fire")
		}
		if len(rows) != 2 {
			t.Fatalf("SourceChanges rows = %d, want 2 v1 effects", len(rows))
		}
		for _, r := range rows {
			if r.Actor != string(sourceledger.ActorUser) {
				t.Fatalf("SourceChanges mixed state row = %+v, want user", r)
			}
		}
		afterRows, _, err := readers.SourceChanges(ctx, recordrelations.Request{})
		testutil.FailErr(t, "SourceChanges after update", err)
		if len(afterRows) != 4 {
			t.Fatalf("SourceChanges after update = %d, want 4", len(afterRows))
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
			t.Fatal("concurrent update hook did not fire")
		}
		if len(rows) != 1 || rows[0].Text != "a-v1" || rows[0].Actor == nil || *rows[0].Actor != string(sourceledger.ActorUser) {
			t.Fatalf("SourceDiff rows = %+v, want single v1 user line", rows)
		}
		afterRows, _, err := readers.SourceDiff(ctx, recordrelations.Request{
			Equal: map[string]any{
				"path":            "a.txt",
				"base_version_id": sourcerelations.VersionSelectorBaseline,
				"head_version_id": sourcerelations.VersionSelectorHead,
			},
		})
		testutil.FailErr(t, "SourceDiff after update", err)
		if len(afterRows) != 2 || afterRows[1].Text != "a-v2" {
			t.Fatalf("SourceDiff after update = %+v, want 2 lines ending with a-v2", afterRows)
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
	_, _, _, tctx := newLedgerFixture(t)
	ctx := t.Context()

	settledCh := make(chan struct{})
	var settledDone atomic.Bool
	var openedBeforeSettle atomic.Bool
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

	readers := &recordrelations.Readers{}
	sourcerelations.BindRoot(readers, sourcerelations.RootConfig{
		ProjectID: "p1",
		SessionID: "s1",
		Root:      tctx.Source.Roots[0],
		AllRoots:  tctx.Source.Roots,
		Branch:    sourcebranch.Trunk,
		History:   history,
		Readable: func(context.Context) (func(string) bool, error) {
			if !settledDone.Load() {
				openedBeforeSettle.Store(true)
			}
			return func(string) bool { return true }, nil
		},
		SettleBudget: time.Second,
	})

	_, _, err := readers.SourceLines(ctx, recordrelations.Request{})
	testutil.FailErr(t, "SourceLines", err)
	if openedBeforeSettle.Load() {
		t.Fatal("ReadView was opened before settle completed")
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

	allowAll := staticBoundary{profileOK: true, rulesOK: true, reach: recordrelations.Reach{Kinds: recordrelations.AllKinds()}}
	authCtx := allowAll.context(tctx)
	auth := sourcerelations.ResolveVersionAuthority(ctx, allowAll, authCtx)

	// Worker workspace with empty WorkerJobID makes SourceBranch return a real error.
	badBranchCtx := authCtx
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

	allowAll := staticBoundary{profileOK: true, rulesOK: true, reach: recordrelations.Reach{Kinds: recordrelations.AllKinds()}}
	authCtx := allowAll.context(tctx)
	authCtx.Source.History = history
	auth := sourcerelations.ResolveVersionAuthority(ctx, allowAll, authCtx)
	if _, _, err := sourcerelations.MaterializeVersionFile(ctx, authCtx, auth, outputDir, "versions/head/app/a.txt"); !errors.Is(err, tools.ErrReadViewUnsupported) {
		t.Fatalf("MaterializeVersionFile error = %v, want ErrReadViewUnsupported", err)
	}
}
