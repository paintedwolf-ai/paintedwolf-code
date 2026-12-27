package sourcerelations_test

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/sourcebranch"
	"github.com/lycaon/lycaon/internal/sourceledger"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/sourcerelations"
	"github.com/lycaon/lycaon/internal/workspacebaseline"
	"github.com/lycaon/lycaon/pkg/api"
)

// endlessHistory is a session with more changes to one file than a read holds.
type endlessHistory struct {
	tools.SourceFileHistory
	effect sourceledger.Effect
}

func (h endlessHistory) EffectsBetweenOnBranch(_ context.Context, _ string, _ map[string]sourcebranch.ID, _, through int64, limit int) ([]sourceledger.Effect, error) {
	next := through
	if next == 0 {
		next = 1 << 40
	}
	page := make([]sourceledger.Effect, limit)
	for i := range page {
		page[i] = h.effect
		page[i].Ordinal = next - int64(i)
	}
	return page, nil
}

// brokenTree is a worker folder that cannot be compared.
type brokenTree struct {
	tools.SourceTreeReader
	err error
}

func (t brokenTree) TreeChanges(context.Context, tools.SourceTree) ([]workspacebaseline.Change, error) {
	return nil, t.err
}

func TestSourceFilesReportsWhatItCouldNotRead(t *testing.T) {
	store, _, outputDir, tctx := newLedgerFixture(t)
	_, err := store.Checkpoints.CreateStructuralCheckpoint(t.Context(), sourceledger.StructuralCheckpointInput{
		ProjectID: "p1", Kind: sourceledger.CheckpointTurn, Label: "Turn start", SessionID: "s1", Turn: 1,
	})
	testutil.FailErr(t, "start the turn", err)
	testutil.FailErr(t, "create", store.Record(t.Context(), sourceledger.RecordInput{
		RecordLocation: sourceledger.RecordLocation{RootID: "r1", Path: "a.go", EntryKind: sourceledger.EntryKindFile},
		ProjectID:      "p1", Op: api.SourceChangeOpCreate, Origin: api.SourceChangeOriginAgent, SessionID: "s1", Turn: 1,
		After: []byte("package a\n"), TS: time.Date(2026, 12, 22, 1, 0, 0, 0, time.UTC),
	}))
	read := func(change func(*sourcerelations.RootConfig)) ([]recordrelations.SourceFilesRow, []string) {
		t.Helper()
		cfg := sourcerelations.RootConfig{
			ProjectID: "p1", SessionID: "s1", Root: tctx.Source.Roots[0], AllRoots: tctx.Source.Roots,
			Branch: sourcebranch.Trunk, History: tctx.Source.History, Readable: everyPath,
		}
		change(&cfg)
		readers := &recordrelations.Readers{}
		sourcerelations.BindRoot(readers, cfg)
		rows, gaps, err := readers.SourceFiles(t.Context(), recordrelations.Request{})
		testutil.FailErr(t, "read source_files", err)
		var reasons []string
		for _, gap := range gaps {
			reasons = append(reasons, string(gap.Reason))
		}
		return rows, reasons
	}
	worker := func(tree error) func(*sourcerelations.RootConfig) {
		return func(cfg *sourcerelations.RootConfig) {
			branch, err := sourcebranch.FromKindAndJob(api.SourceWorkspaceKindWorker, "job")
			testutil.FailErr(t, "worker branch", err)
			cfg.Branch, cfg.WorkspaceKind, cfg.History.Tree = branch, api.SourceWorkspaceKindWorker, brokenTree{err: tree}
		}
	}

	rows, gaps := read(func(*sourcerelations.RootConfig) {})
	if len(rows) != 1 || len(gaps) != 0 {
		t.Fatalf("recorded history = %+v with gaps %v, want one row and none", rows, gaps)
	}
	version, ok := sourcerelations.ParseVersionPath((*rows[0].HeadPath)[len("@output/"):])
	if !ok {
		t.Fatalf("unparsed version path %q", *rows[0].HeadPath)
	}
	effects, err := tctx.Source.History.Files.EffectsBetweenOnBranch(t.Context(), "p1", map[string]sourcebranch.ID{"r1": sourcebranch.Trunk}, 0, 0, 1)
	testutil.FailErr(t, "read effect", err)

	// Record a file on the worker branch too so we verify already-read rows
	// remain alongside a tree-comparison gap.
	workerBranch, err := sourcebranch.FromKindAndJob(api.SourceWorkspaceKindWorker, "job")
	testutil.FailErr(t, "worker branch", err)
	testutil.FailErr(t, "worker create", store.Record(t.Context(), sourceledger.RecordInput{
		RecordLocation: sourceledger.RecordLocation{RootID: "r1", Path: "w.go", EntryKind: sourceledger.EntryKindFile},
		ProjectID:      "p1", BranchID: workerBranch, Op: api.SourceChangeOpCreate, Origin: api.SourceChangeOriginAgent, SessionID: "s1", Turn: 1,
		After: []byte("package w\n"), TS: time.Date(2026, 12, 22, 1, 5, 0, 0, time.UTC),
	}))

	for name, tc := range map[string]struct {
		change   func(*sourcerelations.RootConfig)
		want     recordrelations.IncompleteReason
		wantRows int
	}{
		"session never recorded": {func(cfg *sourcerelations.RootConfig) { cfg.SessionID = "unseen" }, recordrelations.ReasonUnrecordedHistory, 0},
		"more changes than fit": {func(cfg *sourcerelations.RootConfig) {
			cfg.History.Files = endlessHistory{cfg.History.Files, effects[0]}
		}, recordrelations.ReasonBudget, 1},
		"unreadable view":        {worker(errors.New("view unreadable: permission denied")), recordrelations.ReasonLedgerUnavailable, 1},
		"damaged starting state": {worker(errors.New("baseline manifest corrupt")), recordrelations.ReasonLedgerUnavailable, 1},
		"folder too slow":        {worker(context.DeadlineExceeded), recordrelations.ReasonBudget, 1},
	} {
		gotRows, gotGaps := read(tc.change)
		if !slices.Equal(gotGaps, []string{string(tc.want)}) {
			t.Errorf("%s: gaps %v, want %s", name, gotGaps, tc.want)
		}
		if len(gotRows) != tc.wantRows {
			t.Errorf("%s: rows %d, want %d (already-read rows must stay next to gap)", name, len(gotRows), tc.wantRows)
		}
	}

	// A new label changes how the version is spelled, not which bytes it names.
	tctx.Source.Roots[0].Label = "renamed"
	renamed, _ := read(func(*sourcerelations.RootConfig) {})
	if renamed[0].RootId != rows[0].RootId || *renamed[0].HeadPath == *rows[0].HeadPath {
		t.Fatalf("renamed root = %+v, was %+v", renamed[0], rows[0])
	}
	now, _ := sourcerelations.ParseVersionPath((*renamed[0].HeadPath)[len("@output/"):])
	_, meta, err := sourcerelations.MaterializeVersionFile(t.Context(), tctx, positiveAuth("r1"), outputDir, "versions/"+now.Version+"/"+now.Label+"/"+now.RelPath)
	testutil.FailErr(t, "open under the new label", err)
	if meta.RootID != "r1" || meta.RelPath != version.RelPath {
		t.Fatalf("new label opened %+v", meta)
	}
}
