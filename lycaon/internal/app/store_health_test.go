package app

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/app/persistence"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestIntegrityFailureStopsRunnerAndStoreCoupledMaintenance(t *testing.T) {
	store := testdbfixture.Open(t, "store.db")
	_, err := store.ExecContext(t.Context(), `PRAGMA foreign_keys=OFF`)
	testutil.FailErr(t, "disable fixture foreign keys", err)
	_, err = store.ExecContext(t.Context(), `INSERT INTO project_roots(id,project_id,path,label,added_at) VALUES('invalid','absent','/absent','absent','2026-01-01T00:00:00Z')`)
	testutil.FailErr(t, "inject damaged relation", err)
	app := &ServeApp{resources: &runtimeResources{db: store}}
	runner := &backgroundRunner{name: "store-integrity-audit", run: func(ctx context.Context) error {
		// The runner audits a store whose audit is pending, then parks.
		if err := db.AuditIntegrity(ctx, store); err != nil {
			return err
		}
		<-ctx.Done()
		return ctx.Err()
	}, retryDelay: func(int) time.Duration {
		t.Error("permanent integrity failure entered retry")
		return time.Millisecond
	}}
	done := make(chan struct{})
	go func() { defer close(done); app.superviseRunner(t.Context(), runner) }()
	select {
	case <-app.storeFailed():
	case <-t.Context().Done():
		t.Fatal("serve loop did not receive the integrity failure")
	}
	select {
	case <-done:
	case <-t.Context().Done():
		t.Fatal("integrity runner did not settle")
	}
	if err := (&persistence.Runtime{Database: store}).Verify(); !errors.Is(err, db.ErrStoreIncompatible) {
		t.Fatalf("maintenance guard = %v", err)
	}
	if err := reconcileStoreCoupledStorage(&serveBuilder{storage: persistence.Runtime{Database: store}}, t.Context()); !errors.Is(err, db.ErrStoreIncompatible) {
		t.Fatalf("reconcile = %v", err)
	}
}

func TestReconcileStoreCoupledStoragePreservesRemovalConflictAndClearsResolvedResidual(t *testing.T) {
	dataDir := t.TempDir()
	t.Setenv("LYCAON_CONFIG_DIR", dataDir)
	store := testdbfixture.Open(t, "store.db")
	reg := project.NewSQLRegistry(store)
	ctx := t.Context()

	p, err := reg.Create(ctx, project.CreateParams{Draft: true})
	testutil.FailErr(t, "create draft", err)
	draftsDir := enginepaths.DraftsRootUnder(dataDir)
	collision := filepath.Join(draftsDir, p.ID+".paintedwolf-promote-removal")
	testutil.FailErr(t, "seed collision", os.WriteFile(collision, []byte("keep"), 0o600))
	orphan := filepath.Join(draftsDir, "orphan-proj")
	testutil.FailErr(t, "seed orphan", os.MkdirAll(orphan, 0o700))

	residualPath := filepath.Join(draftsDir, p.ID)
	_, err = store.ExecContext(ctx, `UPDATE projects SET promotion_residual_code = ?, promotion_residual_path = ? WHERE id = ?`,
		string(project.PromotionResidualUnownedDraft), residualPath, p.ID)
	testutil.FailErr(t, "seed residual", err)

	builder := &serveBuilder{storage: persistence.Runtime{
		Database:  store,
		Directory: dataDir,
		Projects:  reg,
	}}
	testutil.FailErr(t, "reconcile with residual present", reconcileStoreCoupledStorage(builder, ctx))
	if data, readErr := os.ReadFile(collision); readErr != nil || string(data) != "keep" {
		t.Fatalf("collision after sweep = %q err=%v", data, readErr)
	}
	if _, statErr := os.Lstat(orphan); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("orphan survived sweep: %v", statErr)
	}
	stillSet, err := reg.Get(ctx, p.ID)
	testutil.FailErr(t, "get project while residual exists", err)
	if stillSet.PromotionResidual == nil {
		t.Fatal("residual cleared while path still exists")
	}

	testutil.FailErr(t, "remove residual path", os.RemoveAll(residualPath))
	testutil.FailErr(t, "reconcile after residual removed", reconcileStoreCoupledStorage(builder, ctx))
	cleared, err := reg.Get(ctx, p.ID)
	testutil.FailErr(t, "get project after residual cleared", err)
	if cleared.PromotionResidual != nil {
		t.Fatalf("residual not cleared after verified removal: %#v", cleared.PromotionResidual)
	}
}

// The daily clean-up removes checkpoint folders of sources that no root names. A
// source on a disk that is absent keeps its folder, and nothing goes while a root
// cannot be resolved.
func TestReconcileStoreCoupledStorageKeepsCheckpointsOfNamedSources(t *testing.T) {
	dataDir, store := t.TempDir(), testdbfixture.Open(t, "store.db")
	registry := project.NewSQLRegistry(store)
	base, err := filepath.EvalSymlinks(t.TempDir())
	testutil.FailErr(t, "resolve base", err)
	stored, disk := filepath.Join(base, "stored"), filepath.Join(base, "disk")
	testutil.FailErr(t, "create source", os.Mkdir(stored, 0o700))
	_, err = registry.Create(t.Context(), project.CreateParams{Name: "p", Roots: []project.AttachRootParams{{Path: stored}}})
	testutil.FailErr(t, "create project", err)
	testutil.FailErr(t, "move source to disk", os.Rename(stored, disk))
	testutil.FailErr(t, "link its old path", os.Symlink(disk, stored))

	checkpoints := enginepaths.SessionCheckpointsRootUnder(dataDir)
	onDisk, orphan := enginepaths.ProjectCheckpointDir(checkpoints, disk), enginepaths.ProjectCheckpointDir(checkpoints, filepath.Join(base, "nobody"))
	for _, dir := range []string{onDisk, orphan} {
		testutil.FailErr(t, "save checkpoints", os.MkdirAll(dir, 0o700))
	}
	builder := &serveBuilder{storage: persistence.Runtime{Database: store, Directory: dataDir, Projects: registry}}
	reconcile := func(state string, orphanKept bool) {
		t.Helper()
		testutil.FailErr(t, "reconcile", reconcileStoreCoupledStorage(builder, t.Context()))
		if _, err := os.Stat(onDisk); err != nil {
			t.Fatalf("%s: checkpoints of an attached source are gone: %v", state, err)
		}
		if _, err := os.Stat(orphan); (err == nil) != orphanKept {
			t.Fatalf("%s: orphan kept = %v, want %v", state, err == nil, orphanKept)
		}
	}
	testutil.FailErr(t, "drop link", os.Remove(stored))
	testutil.FailErr(t, "link a loop", os.Symlink(stored, stored))
	reconcile("unresolved root", true)
	testutil.FailErr(t, "drop loop", os.Remove(stored))
	testutil.FailErr(t, "restore link", os.Symlink(disk, stored))
	testutil.FailErr(t, "disconnect disk", os.Remove(disk))
	reconcile("absent disk", false)
}
