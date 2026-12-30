package sourcerelations

import (
	"context"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/sourcebranch"
	"github.com/lycaon/lycaon/internal/sourceledger"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestSourceFilesReportsBudgetGapWhenEffectsExceedCap(t *testing.T) {
	origPage, origCap := sourceFilesPage, sourceFilesEffectCap
	sourceFilesPage, sourceFilesEffectCap = 2, 3
	t.Cleanup(func() {
		sourceFilesPage, sourceFilesEffectCap = origPage, origCap
	})

	ctx := t.Context()
	sqlDB := testdbfixture.OpenPath(t, filepath.Join(t.TempDir(), "app.db"))
	now := time.Date(2026, 12, 22, 1, 0, 0, 0, time.UTC)
	_, err := sqlDB.ExecContext(ctx, `INSERT INTO projects (id, name, last_opened_at, created_at) VALUES (?, ?, ?, ?)`,
		"p1", "demo", now.Format(time.RFC3339), now.Format(time.RFC3339))
	testutil.FailErr(t, "seed project", err)
	rootDir := t.TempDir()
	_, err = sqlDB.ExecContext(ctx, `INSERT INTO project_roots (id, project_id, path, label, is_primary, added_at) VALUES (?, ?, ?, ?, ?, ?)`,
		"r1", "p1", rootDir, "app", 1, now.Format(time.RFC3339))
	testutil.FailErr(t, "seed root", err)

	store := sourceledger.New(sqlDB, filepath.Join(t.TempDir(), "blobs"), sourceledger.Timing{})
	_, err = store.Checkpoints.CreateStructuralCheckpoint(ctx, sourceledger.StructuralCheckpointInput{
		ProjectID: "p1", Kind: sourceledger.CheckpointTurn, Label: "Turn start", SessionID: "s1", Turn: 1,
	})
	testutil.FailErr(t, "create session checkpoint", err)

	var prev []byte
	for i := range 5 {
		next := fmt.Appendf(nil, "v%d\n", i)
		op := api.SourceChangeOpWrite
		if i == 0 {
			op = api.SourceChangeOpCreate
		}
		testutil.FailErr(t, "record effect", store.Record(ctx, sourceledger.RecordInput{
			RecordLocation: sourceledger.RecordLocation{RootID: "r1", Path: "a.go", EntryKind: sourceledger.EntryKindFile},
			ProjectID:      "p1", Op: op, Origin: api.SourceChangeOriginAgent, SessionID: "s1", Turn: 1,
			Before: prev, After: next, TS: now.Add(time.Duration(i) * time.Second),
		}))
		prev = next
	}

	root := projectroot.RootRef{ID: "r1", Label: "app", Path: rootDir, IsPrimary: true}
	readers := &recordrelations.Readers{}
	BindRoot(readers, RootConfig{
		ProjectID: "p1", SessionID: "s1", Root: root, AllRoots: []projectroot.RootRef{root},
		Branch: sourcebranch.Trunk,
		History: tools.SourceHistory{
			Files: store.History, Comparison: store.Comparisons, Git: store.Git,
		},
		Readable: func(context.Context) (func(string) bool, error) {
			return func(string) bool { return true }, nil
		},
	})

	_, gaps, err := readers.SourceFiles(ctx, recordrelations.Request{})
	testutil.FailErr(t, "SourceFiles", err)
	if len(gaps) != 1 || gaps[0].Reason != recordrelations.ReasonBudget {
		t.Fatalf("SourceFiles gaps = %+v, want single ReasonBudget gap", gaps)
	}
}
