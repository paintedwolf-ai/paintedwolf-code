//go:build darwin || linux

package editordoc

import (
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/layeredfs"
	"github.com/lycaon/lycaon/internal/layeredfs/checkpoint"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/textfile"
)

func TestRestrictedPromotionWithOpenDocument(t *testing.T) {
	for _, mode := range []os.FileMode{0, 0400} {
		for _, dirty := range []bool{false, true} {
			for _, commit := range []bool{false, true} {
				t.Run(fmt.Sprintf("%04o/dirty=%t/commit=%t", mode, dirty, commit), func(t *testing.T) {
					checkRestrictedPromotion(t, mode, dirty, commit)
				})
			}
		}
	}
}

func checkRestrictedPromotion(t *testing.T, mode os.FileMode, dirty, commit bool) {
	t.Helper()
	const name, base, landed = "a.txt", "base\n", "promoted base\n"
	ctx := t.Context()
	f := newExternalFixture(t, map[string]string{name: base})
	before := f.open(t, name)
	file := filepath.Join(f.root, name)
	ref := PathRef{RootID: f.rootID, Path: name}
	hold := holdPromoted(t, f, name)
	defer hold.Release(ctx, false)
	txn, err := checkpoint.BeginTransaction(checkpoint.TransactionConfig{
		Dir: filepath.Join(t.TempDir(), "landing"), ID: "editor",
		ReadLanded: func(changes map[string]checkpoint.LandedChange) error {
			hold.ObserveLanded(ctx, ref, changes[file].After.SHA256)
			return nil
		},
	})
	testutil.FailErr(t, "begin landing", err)
	defer func() { testutil.FailErr(t, "finish rollback", txn.Rollback(ctx)) }()
	change := checkpoint.PlannedChange{
		Path:        layeredfs.QualifiedPath{RootID: f.rootID, Rel: name},
		Action:      checkpoint.ActionWriteRegular,
		Mode:        mode,
		MergedBytes: []byte(landed),
	}
	testutil.FailErr(t, "land file", txn.ApplyChanges(ctx, map[string]string{f.rootID: f.root}, []checkpoint.PlannedChange{change}, nil))
	info, err := os.Stat(file)
	testutil.FailErr(t, "check landed permissions", err)
	if info.Mode().Perm() != mode {
		t.Fatalf("landed mode = %o, want %o", info.Mode().Perm(), mode)
	}

	// The person can edit between the file observation and the commit.
	want := landed
	if dirty {
		before, err = f.service.ReplaceSnapshot(ctx, before.ID, f.project.ID, SnapshotReplacement{
			DocumentCommand: DocumentCommand{ClientID: "window", OperationID: uuid.NewString(), ExpectedRevision: before.Revision},
			Content:         base + "user edits\n",
			EOL:             "lf",
		})
		testutil.FailErr(t, "edit draft before staging", err)
		want += "user edits\n"
	}
	count := contributionCount(t, f, before.ID)
	*f.changes = nil
	if !commit {
		testutil.FailErr(t, "roll back observed landing", txn.Rollback(ctx))
		hold.Release(ctx, false)
		stored, err := f.store.Get(ctx, before.ID)
		testutil.FailErr(t, "reload after rollback", err)
		body, err := os.ReadFile(file)
		testutil.FailErr(t, "read restored file", err)
		if string(body) != base || stored.Revision != before.Revision || stored.Draft != before.Draft ||
			stored.BaseSHA256 != before.BaseSHA256 || stored.Dirty != dirty || len(*f.changes) != 0 || contributionCount(t, f, before.ID) != count {
			t.Fatalf("rollback changed file %q or document %+v", body, stored)
		}
		return
	}
	result := hold.Stage(ctx, []PromotedDocumentSync{promotedSync(f, name, 1)})[ref]
	if result.DocumentID != before.ID || result.TextBefore == nil || result.TextAfter == nil || result.TextBefore.Revision != before.Revision {
		t.Fatalf("missing staged text history: %+v", result)
	}
	testutil.FailErr(t, "commit document", f.store.Tx(ctx, func(tx *sql.Tx) error { return hold.CommitTx(ctx, tx) }))
	hold.Release(ctx, true)
	testutil.FailErr(t, "finish landing", txn.Commit())
	stored, err := f.store.Get(ctx, before.ID)
	testutil.FailErr(t, "read committed document", err)
	if stored.Draft != want || stored.Dirty != dirty || stored.BaseContent != landed || stored.BaseSHA256 != textfile.SHA256([]byte(landed)) ||
		stored.Revision != before.Revision+1 || result.TextAfter.Revision != stored.Revision || len(*f.changes) != 1 ||
		(*f.changes)[0].Document.Draft != want || contributionCount(t, f, before.ID) != count+1 {
		t.Fatalf("landed document = %+v, changes = %+v", stored, *f.changes)
	}
	var job string
	testutil.FailErr(t, "read worker contribution", f.store.db.QueryRowContext(ctx,
		"SELECT job_id FROM source_text_contributions WHERE document_id=? AND revision=?", stored.ID, stored.Revision).Scan(&job))
	if job != "worker-job-42" {
		t.Fatalf("worker contribution credited to %q", job)
	}
}
