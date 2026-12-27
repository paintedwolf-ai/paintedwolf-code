package sourcerelations_test

import (
	"context"
	"sync"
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

type toggleWindows struct {
	mu   sync.Mutex
	open []sourceledger.SessionWindow
}

func (w *toggleWindows) setOpen(windows []sourceledger.SessionWindow) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.open = windows
}

func (w *toggleWindows) OpenSessionWindows(string, string) []sourceledger.SessionWindow {
	w.mu.Lock()
	defer w.mu.Unlock()
	out := make([]sourceledger.SessionWindow, len(w.open))
	copy(out, w.open)
	return out
}

type hookedFiles struct {
	tools.SourceFileHistory
	onRead func()
}

func (h *hookedFiles) QueryRootEffects(ctx context.Context, q sourceledger.RootEffectsQuery) (sourceledger.RootEffectsSnapshot, error) {
	h.onRead()
	return h.SourceFileHistory.QueryRootEffects(ctx, q)
}

func (h *hookedFiles) QueryAttribution(ctx context.Context, projectID string, branch sourcebranch.ID, rootID, path string) (sourceledger.AttributionResult, error) {
	h.onRead()
	return h.SourceFileHistory.QueryAttribution(ctx, projectID, branch, rootID, path)
}

func (h *hookedFiles) ResolveHeadByFile(ctx context.Context, projectID string, branch sourcebranch.ID, fileID string) (sourceledger.BranchHead, error) {
	h.onRead()
	return h.SourceFileHistory.ResolveHeadByFile(ctx, projectID, branch, fileID)
}

type hookedComparison struct {
	tools.SourceComparison
	onRead func()
}

func (h *hookedComparison) CompareVersionPair(ctx context.Context, projectID, baseVID, headVID string) (sourceledger.Comparison, error) {
	h.onRead()
	return h.SourceComparison.CompareVersionPair(ctx, projectID, baseVID, headVID)
}

func hasSettlingGap(gaps []recordrelations.Incomplete) bool {
	for _, g := range gaps {
		if g.Reason == recordrelations.ReasonSettling && g.Count > 0 {
			return true
		}
	}
	return false
}

func TestAllFourHistoryTablesReportCommandStartedDuringRead(t *testing.T) {
	store, _, _, tctx := newLedgerFixture(t)
	ctx := t.Context()
	at := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)

	_, err := store.Checkpoints.CreateStructuralCheckpoint(ctx, sourceledger.StructuralCheckpointInput{
		ProjectID: "p1", Kind: sourceledger.CheckpointTurn, Label: "Turn start", SessionID: "s1", Turn: 1,
	})
	testutil.FailErr(t, "create session checkpoint", err)

	testutil.FailErr(t, "record v1", store.Record(ctx, sourceledger.RecordInput{
		RecordLocation: sourceledger.RecordLocation{RootID: "r1", Path: "a.txt", EntryKind: sourceledger.EntryKindFile},
		ProjectID:      "p1",
		Op:             api.SourceChangeOpCreate,
		Origin:         api.SourceChangeOriginUser,
		SessionID:      "s1",
		Turn:           1,
		After:          []byte("line1\n"),
		TS:             at,
	}))
	v1, err := store.History.ResolveHead(ctx, "p1", sourcebranch.Trunk, "r1", "a.txt")
	testutil.FailErr(t, "resolve v1", err)

	openWin, err := store.Commands.OpenCommandWindow(ctx, sourceledger.CommandWindowInput{
		ProjectID:   "p1",
		SessionID:   "s1",
		ToolName:    "run",
		CommandLine: "true",
		Roots: []sourceledger.RootSpec{{
			ID:   tctx.Source.Roots[0].ID,
			Path: tctx.Source.Roots[0].Path,
		}},
	})
	testutil.FailErr(t, "open command window", err)
	t.Cleanup(func() { _ = openWin.Close(context.Background()) })

	testutil.FailErr(t, "record v2", store.Record(ctx, sourceledger.RecordInput{
		RecordLocation:  sourceledger.RecordLocation{RootID: "r1", Path: "a.txt", EntryKind: sourceledger.EntryKindFile},
		ProjectID:       "p1",
		Op:              api.SourceChangeOpWrite,
		Origin:          api.SourceChangeOriginAgent,
		SessionID:       "s1",
		Turn:            2,
		ToolName:        "edit",
		CommandWindowID: openWin.ID,
		Before:          []byte("line1\n"),
		After:           []byte("line1\nline2\n"),
		TS:              at.Add(time.Second),
	}))
	v2, err := store.History.ResolveHead(ctx, "p1", sourcebranch.Trunk, "r1", "a.txt")
	testutil.FailErr(t, "resolve v2", err)

	win := &toggleWindows{}
	openDuring := func() {
		win.setOpen([]sourceledger.SessionWindow{{ID: openWin.ID}})
	}

	history := tctx.Source.History
	history.Windows = win
	history.Files = &hookedFiles{SourceFileHistory: store.History, onRead: openDuring}
	history.Comparison = &hookedComparison{SourceComparison: store.Comparisons, onRead: openDuring}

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

	t.Run("source_changes", func(t *testing.T) {
		win.setOpen(nil)
		_, gaps, err := readers.SourceChanges(ctx, recordrelations.Request{})
		testutil.FailErr(t, "SourceChanges", err)
		if !hasSettlingGap(gaps) {
			t.Fatalf("SourceChanges gaps = %+v, want settling gap", gaps)
		}
	})

	t.Run("source_diff", func(t *testing.T) {
		win.setOpen(nil)
		_, gaps, err := readers.SourceDiff(ctx, recordrelations.Request{
			Equal: map[string]any{
				"path":            "a.txt",
				"base_version_id": v1.VersionID,
				"head_version_id": v2.VersionID,
			},
		})
		testutil.FailErr(t, "SourceDiff", err)
		if !hasSettlingGap(gaps) {
			t.Fatalf("SourceDiff gaps = %+v, want settling gap", gaps)
		}
	})

	t.Run("source_lines", func(t *testing.T) {
		win.setOpen(nil)
		_, gaps, err := readers.SourceLines(ctx, recordrelations.Request{
			Equal: map[string]any{"path": "a.txt"},
		})
		testutil.FailErr(t, "SourceLines", err)
		if !hasSettlingGap(gaps) {
			t.Fatalf("SourceLines gaps = %+v, want settling gap", gaps)
		}
	})

	t.Run("source_files", func(t *testing.T) {
		win.setOpen(nil)
		rows, gaps, err := readers.SourceFiles(ctx, recordrelations.Request{})
		testutil.FailErr(t, "SourceFiles", err)
		if !hasSettlingGap(gaps) {
			t.Fatalf("SourceFiles gaps = %+v, want settling gap", gaps)
		}
		if len(rows) != 1 || rows[0].Settled != 0 {
			t.Fatalf("SourceFiles rows = %+v, want 1 row with Settled=0", rows)
		}
	})
}

func TestWindowGapsCountsFailureInEitherObservation(t *testing.T) {
	store, _, _, tctx := newLedgerFixture(t)
	ctx := t.Context()

	cases := []struct {
		name         string
		beforeFailed bool
		afterFailed  bool
	}{
		{name: "fails_during_read", beforeFailed: false, afterFailed: true},
		{name: "failed_before_read", beforeFailed: true, afterFailed: false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			win := &toggleWindows{}
			win.setOpen([]sourceledger.SessionWindow{{ID: "w-1", Incomplete: tc.beforeFailed}})

			history := tctx.Source.History
			history.Windows = win
			history.Files = &hookedFiles{
				SourceFileHistory: store.History,
				onRead: func() {
					win.setOpen([]sourceledger.SessionWindow{{ID: "w-1", Incomplete: tc.afterFailed}})
				},
			}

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

			_, gaps, err := readers.SourceChanges(ctx, recordrelations.Request{})
			testutil.FailErr(t, "SourceChanges", err)
			if hasSettlingGap(gaps) {
				t.Fatalf("gaps = %+v, must not report settling when command failed in either observation", gaps)
			}
			var unrecordedCount int64
			for _, g := range gaps {
				if g.Reason == recordrelations.ReasonUnrecordedHistory {
					unrecordedCount += g.Count
				}
			}
			if unrecordedCount != 1 {
				t.Fatalf("gaps = %+v, want ReasonUnrecordedHistory count 1", gaps)
			}
		})
	}
}
