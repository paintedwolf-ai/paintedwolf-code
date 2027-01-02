//go:build darwin || linux

package editordoc

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/projectsource"
	"github.com/lycaon/lycaon/internal/sourcebranch"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestClosingTheLastOutsideTabReleasesItsUnreferencedFile(t *testing.T) {
	f := newExternalFixture(t, nil)
	ctx := t.Context()
	folder, err := filepath.EvalSymlinks(t.TempDir())
	testutil.FailErr(t, "resolve fixture folder", err)
	name := filepath.Join(folder, "outside.txt")
	testutil.FailErr(t, "write outside file", os.WriteFile(name, []byte("live text"), 0o600))
	rel, ok := projectroot.OutsideRel(name)
	if !ok {
		t.Fatal("fixture lacks an outside address")
	}
	rootID, err := db.New(f.store.db).GetProjectOutsideRootID(ctx, f.project.ID)
	testutil.FailErr(t, "resolve outside namespace", err)
	f.project.Outside = project.Root{ID: rootID, Path: projectroot.OutsidePath, Kind: project.RootKindOutside}
	p := project.WithOutside(f.project)
	one, two := "window:one", "window:two"
	first, err := f.service.Open(ctx, p, rel, rootID, "", one, nil)
	testutil.FailErr(t, "open first tab", err)
	second, err := f.service.Open(ctx, p, rel, rootID, "", two, nil)
	testutil.FailErr(t, "open second tab", err)
	if first.ID != second.ID {
		t.Fatalf("tabs hold different documents: %s and %s", first.ID, second.ID)
	}

	testutil.FailErr(t, "leave first tab", f.service.Leave(ctx, first.ID, p.ID, one, ""))
	testutil.FailErr(t, "release first tab", f.service.ReplaceRetention(ctx, p.ID, one, nil, nil, nil))
	if _, err := f.store.Get(ctx, first.ID); err != nil {
		t.Fatalf("second tab lost the document: %v", err)
	}
	testutil.FailErr(t, "leave second tab", f.service.Leave(ctx, second.ID, p.ID, two, ""))
	testutil.FailErr(t, "release second tab", f.service.ReplaceRetention(ctx, p.ID, two, nil, nil, nil))
	if _, err := f.store.Get(ctx, second.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("closed, unreferenced document = %v", err)
	}
	if _, err := f.service.history.ResolveHead(ctx, p.ID, sourcebranch.Trunk, rootID, rel); err == nil {
		t.Fatal("closing the last tab left an unreferenced outside file")
	}
	data, err := os.ReadFile(name)
	testutil.FailErr(t, "read original disk file", err)
	if string(data) != "live text" {
		t.Fatalf("closing a tab changed the disk file: %q", data)
	}
}

func TestOutsideSaveRejectsAReplacementParent(t *testing.T) {
	f := newExternalFixture(t, nil)
	ctx := t.Context()
	parent, err := filepath.EvalSymlinks(t.TempDir())
	testutil.FailErr(t, "resolve outside fixture", err)
	dir := filepath.Join(parent, "observed")
	testutil.FailErr(t, "make outside parent", os.Mkdir(dir, 0o700))
	name := filepath.Join(dir, "outside.txt")
	testutil.FailErr(t, "write original source", os.WriteFile(name, []byte("original"), 0o600))
	rel, ok := projectroot.OutsideRel(name)
	if !ok {
		t.Fatal("fixture lacks an outside address")
	}
	rootID, err := db.New(f.store.db).GetProjectOutsideRootID(ctx, f.project.ID)
	testutil.FailErr(t, "resolve namespace", err)
	f.project.Outside = project.Root{ID: rootID, Path: projectroot.OutsidePath, Kind: project.RootKindOutside}
	const client = "window"
	d, err := f.service.Open(ctx, f.project, rel, rootID, "", client, nil)
	testutil.FailErr(t, "open outside document", err)
	edit := func(d *Document, content string) *Document {
		next, err := f.service.ReplaceSnapshot(ctx, d.ID, f.project.ID, SnapshotReplacement{
			DocumentCommand: DocumentCommand{ClientID: client, OperationID: uuid.NewString(), ExpectedRevision: d.Revision},
			Content:         content, EOL: "lf",
		})
		testutil.FailErr(t, "accept draft", err)
		return next
	}
	d = edit(d, "saved")
	d, err = f.service.Save(ctx, f.project, d.ID, client, uuid.NewString(), "", 0, d.Revision)
	testutil.FailErr(t, "save in the observed directory", err)
	d = edit(d, "unsaved")
	testutil.FailErr(t, "move observed directory", os.Rename(dir, dir+"-old"))
	testutil.FailErr(t, "make replacement directory", os.Mkdir(dir, 0o700))
	testutil.FailErr(t, "put the same bytes in the replacement", os.WriteFile(name, []byte("saved"), 0o600))
	_, err = f.service.Save(ctx, f.project, d.ID, client, uuid.NewString(), "", 0, d.Revision)
	if !errors.Is(err, projectsource.ErrSourceWriteConflict) {
		t.Fatalf("replacement directory received a save: %v", err)
	}
	read, err := os.ReadFile(name)
	testutil.FailErr(t, "read replacement", err)
	if string(read) != "saved" {
		t.Fatalf("replacement bytes changed to %q", read)
	}
	remaining, err := f.store.Get(ctx, d.ID)
	testutil.FailErr(t, "read retained draft", err)
	if !remaining.Dirty || remaining.Draft != "unsaved" {
		t.Fatalf("refused save lost the draft: %+v", remaining)
	}
}

type countingTxHandle struct {
	db.Handle
	txCount *atomic.Int64
}

func (h countingTxHandle) BeginTx(ctx context.Context, opts *sql.TxOptions) (*sql.Tx, error) {
	h.txCount.Add(1)
	return h.Handle.BeginTx(ctx, opts)
}

func TestClosingLastOutsideTabReleasesInSeparateTransactions(t *testing.T) {
	f := newExternalFixture(t, nil)
	ctx := t.Context()
	folder, err := filepath.EvalSymlinks(t.TempDir())
	testutil.FailErr(t, "resolve fixture folder", err)
	name := filepath.Join(folder, "outside.txt")
	testutil.FailErr(t, "write outside file", os.WriteFile(name, []byte("live text"), 0o600))
	rel, ok := projectroot.OutsideRel(name)
	if !ok {
		t.Fatal("fixture lacks an outside address")
	}
	rootID, err := db.New(f.store.db).GetProjectOutsideRootID(ctx, f.project.ID)
	testutil.FailErr(t, "resolve outside namespace", err)
	f.project.Outside = project.Root{ID: rootID, Path: projectroot.OutsidePath, Kind: project.RootKindOutside}
	p := project.WithOutside(f.project)

	const client = "window:one"
	doc, err := f.service.Open(ctx, p, rel, rootID, "", client, nil)
	testutil.FailErr(t, "open outside tab", err)

	// Seed 300 unreferenced outside files (> outsideFileReleaseBatch=256) so
	// batched release requires multiple separate transactions.
	const now = "2026-12-06T00:00:00Z"
	var outsideRootDirID string
	err = f.store.db.QueryRowContext(ctx, `
		SELECT id FROM source_directories
		WHERE project_id = ? AND branch_id = '' AND root_id = ? AND parent_id IS NULL`, p.ID, rootID).Scan(&outsideRootDirID)
	testutil.FailErr(t, "lookup outside root dir", err)
	_, err = f.store.db.ExecContext(ctx, `
		INSERT OR IGNORE INTO source_directories (id, project_id, root_id, parent_id, name, present, ordinal, observed_ts)
		VALUES ('extra-outside-dir', ?, ?, ?, 'extra-outside-dir', 1, 0, ?)`, p.ID, rootID, outsideRootDirID, now)
	testutil.FailErr(t, "insert outside dir", err)
	seedTx, err := f.store.db.BeginTx(ctx, nil)
	testutil.FailErr(t, "begin seed tx", err)
	defer func() { _ = seedTx.Rollback() }()
	_, err = seedTx.ExecContext(ctx, `
		INSERT INTO source_operations (id, project_id, origin, cause, session_id, capture_quality, started_ts, committed_ts)
		VALUES ('extra-op', ?, 'agent', 'seed', '', 'exact', ?, ?)`, p.ID, now, now)
	testutil.FailErr(t, "insert source operation", err)
	for i := range 300 {
		fid := fmt.Sprintf("extra-file-%04d", i)
		vid := fmt.Sprintf("extra-ver-%04d", i)
		eid := fmt.Sprintf("extra-eff-%04d", i)
		fname := fmt.Sprintf("extra-%04d.txt", i)
		_, err := seedTx.ExecContext(ctx, `INSERT INTO source_files (id, project_id, entry_kind, created_ts) VALUES (?, ?, 'file', ?)`, fid, p.ID, now)
		testutil.FailErr(t, "insert source file", err)
		_, err = seedTx.ExecContext(ctx, `
			INSERT INTO source_versions (id, file_id, project_id, operation_id, root_id, path, state, content_sha256, byte_size, capture_state, capture_quality, created_ts, seq)
			VALUES (?, ?, ?, 'extra-op', ?, ?, 'content', ?, 4, 'metadata_only', 'exact', ?, ?)`,
			vid, fid, p.ID, rootID, fname, fmt.Sprintf("%064x", i+1), now, i+1000)
		testutil.FailErr(t, "insert source version", err)
		_, err = seedTx.ExecContext(ctx, `
			INSERT INTO source_effects (id, project_id, operation_id, file_id, after_version_id, root_id, path, op, entry_kind, ordinal, created_ts)
			VALUES (?, ?, 'extra-op', ?, ?, ?, ?, 'create', 'file', ?, ?)`,
			eid, p.ID, fid, vid, rootID, fname, i+1, now)
		testutil.FailErr(t, "insert source effect", err)
		_, err = seedTx.ExecContext(ctx, `
			INSERT INTO source_head_entries (project_id, branch_id, file_id, version_id, root_id, directory_id, name, state, content_sha256, ordinal, observed_ts)
			VALUES (?, '', ?, ?, ?, 'extra-outside-dir', ?, 'content', ?, ?, ?)`,
			p.ID, fid, vid, rootID, fname, fmt.Sprintf("%064x", i+1), i+1, now)
		testutil.FailErr(t, "insert source head entry", err)
	}
	testutil.FailErr(t, "commit seed tx", seedTx.Commit())

	var txCount atomic.Int64
	origDB := f.store.db
	f.store.db = countingTxHandle{Handle: origDB, txCount: &txCount}
	t.Cleanup(func() { f.store.db = origDB })

	testutil.FailErr(t, "leave last tab", f.service.Leave(ctx, doc.ID, p.ID, client, ""))
	beforeRelease := txCount.Load()
	testutil.FailErr(t, "release last tab", f.service.ReplaceRetention(ctx, p.ID, client, nil, nil, nil))
	releaseTxs := txCount.Load() - beforeRelease

	// Expect: ReplaceRetention tx + evictReadDocument delete tx + >= 2 batched outside release txs.
	if releaseTxs < 4 {
		t.Fatalf("closing last outside tab used %d transactions for 301 outside files, want >= 4 (batched separate transactions)", releaseTxs)
	}
	var remainingOutside int
	err = origDB.QueryRowContext(ctx, `SELECT count(*) FROM source_head_entries h JOIN project_roots r ON r.id = h.root_id WHERE h.project_id = ? AND r.kind = 'outside'`, p.ID).Scan(&remainingOutside)
	testutil.FailErr(t, "count remaining outside files", err)
	if remainingOutside != 0 {
		t.Fatalf("remaining outside head entries = %d, want 0", remainingOutside)
	}
}
