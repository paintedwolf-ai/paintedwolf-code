package project

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/workspace"
)

var errPromotionCrash = errors.New("process stopped")

// crashingRegistry completes a fixed number of durable promotion writes and
// then behaves like a stopped process: every later call fails without effect.
type crashingRegistry struct {
	Registry
	remaining int
	stopped   bool
}

func (r *crashingRegistry) durable(write func() error) error {
	if r.stopped {
		return errPromotionCrash
	}
	if err := write(); err != nil {
		return err
	}
	r.remaining--
	if r.remaining == 0 {
		r.stopped = true
		return errPromotionCrash
	}
	return nil
}

func (r *crashingRegistry) Get(ctx context.Context, id string) (*Project, error) {
	if r.stopped {
		return nil, errPromotionCrash
	}
	return r.Registry.Get(ctx, id)
}

func (r *crashingRegistry) GetPromotion(ctx context.Context, id string) (*Promotion, error) {
	if r.stopped {
		return nil, errPromotionCrash
	}
	return r.Registry.GetPromotion(ctx, id)
}

func (r *crashingRegistry) AdvancePromotion(ctx context.Context, id string, from, to PromotionPhase, source, manifest, lastError string) (*Promotion, error) {
	var out *Promotion
	err := r.durable(func() (err error) {
		out, err = r.Registry.AdvancePromotion(ctx, id, from, to, source, manifest, lastError)
		return err
	})
	return out, err
}

func (r *crashingRegistry) CommitPromotion(ctx context.Context, id string) (*Project, error) {
	var out *Project
	err := r.durable(func() (err error) {
		out, err = r.Registry.CommitPromotion(ctx, id)
		return err
	})
	return out, err
}

func (r *crashingRegistry) DeletePromotion(ctx context.Context, id string) error {
	return r.durable(func() error { return r.Registry.DeletePromotion(ctx, id) })
}

type promotionCrashFixture struct {
	dbPath      string
	projectID   string
	source      string
	destination string
	digest      string
}

func unlockTree(root string) error {
	return filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		if err != nil || !entry.IsDir() {
			return err
		}
		return os.Chmod(path, 0o700)
	})
}

func newPromotionCrashFixture(t *testing.T, lockBeforeStage func(source string) string) (*promotionCrashFixture, *SQLRegistry) {
	t.Helper()
	t.Setenv("LYCAON_CONFIG_DIR", t.TempDir())
	ctx := t.Context()
	f := &promotionCrashFixture{dbPath: filepath.Join(t.TempDir(), "store.db"), destination: t.TempDir()}
	sqlDB, err := db.Open(f.dbPath)
	testutil.FailErr(t, "open store", err)
	t.Cleanup(func() { _ = sqlDB.Close() })
	reg := NewSQLRegistry(sqlDB)
	p, err := reg.Create(ctx, CreateParams{Draft: true})
	testutil.FailErr(t, "create draft", err)
	f.projectID, f.source = p.ID, p.Roots[0].Path
	testutil.FailErr(t, "write nested draft folder", os.MkdirAll(filepath.Join(f.source, "notes", "deep"), 0o700))
	for name, body := range map[string]string{"idea.txt": "idea", "notes/a.md": "a", "notes/deep/b.md": "b"} {
		testutil.FailErr(t, "write draft", os.WriteFile(filepath.Join(f.source, name), []byte(body), 0o600))
	}
	if lockBeforeStage != nil {
		testutil.FailErr(t, "lock before stage", os.Chmod(lockBeforeStage(f.source), 0o500))
		t.Cleanup(func() {
			_ = unlockTree(filepath.Dir(f.source))
			_ = unlockTree(f.destination)
		})
	}
	f.digest, err = workspace.TreeSHA256(ctx, f.source)
	testutil.FailErr(t, "hash draft", err)
	_, err = NewPromotionEngine(reg, nil).Create(ctx, p.ID, f.destination, false)
	testutil.FailErr(t, "create promotion", err)
	return f, reg
}

// restart reopens the store and recovers every durable intent, as boot does.
func (f *promotionCrashFixture) restart(t *testing.T) {
	t.Helper()
	ctx := t.Context()
	sqlDB, err := db.Open(f.dbPath)
	testutil.FailErr(t, "reopen store", err)
	t.Cleanup(func() { _ = sqlDB.Close() })
	reg := NewSQLRegistry(sqlDB)
	promotions, err := reg.ListPromotions(ctx)
	testutil.FailErr(t, "list promotions", err)
	for _, promotion := range promotions {
		_, err := NewPromotionEngine(reg, nil).Run(ctx, promotion.ProjectID)
		testutil.FailErr(t, "recover promotion", err)
	}
	p, err := reg.Get(ctx, f.projectID)
	testutil.FailErr(t, "read project", err)
	if p.IsDraft || p.Promotion != nil || len(p.Roots) != 1 || !SamePath(p.Roots[0].Path, f.destination) {
		t.Fatalf("recovered project = %#v", p)
	}
	installed, err := workspace.TreeSHA256(ctx, f.destination)
	testutil.FailErr(t, "hash destination", err)
	if installed != f.digest {
		t.Fatalf("destination digest = %s want %s", installed, f.digest)
	}
	stage, reservation := promotionPaths(f.projectID, f.destination)
	for _, leftover := range []string{f.source, promotedDraftRemovalPath(f.source), stage, reservation} {
		if _, err := os.Lstat(leftover); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("%s remains after recovery: %v", leftover, err)
		}
	}
}

func TestPromotionRestartsAfterCrashAtEveryDurableWrite(t *testing.T) {
	for writes, crashed := 1, true; crashed; writes++ {
		t.Run(fmt.Sprintf("after %d durable writes", writes), func(t *testing.T) {
			f, reg := newPromotionCrashFixture(t, nil)
			_, err := NewPromotionEngine(&crashingRegistry{Registry: reg, remaining: writes}, nil).Run(t.Context(), f.projectID)
			crashed = errors.Is(err, errPromotionCrash)
			if err != nil && !crashed {
				t.Fatalf("promotion failed before the crash: %v", err)
			}
			f.restart(t)
		})
	}
}

func TestPromotionRestartsAfterDraftCleanupFails(t *testing.T) {
	for _, fault := range []struct {
		name              string
		lockBeforeStage   func(source string) string
		lockBeforeCleanup func(f *promotionCrashFixture) string
	}{
		{
			name:              "draft parent",
			lockBeforeCleanup: func(f *promotionCrashFixture) string { return filepath.Dir(f.source) },
		},
		{
			name:            "draft subfolder",
			lockBeforeStage: func(source string) string { return filepath.Join(source, "notes", "deep") },
		},
	} {
		t.Run(fault.name, func(t *testing.T) {
			f, reg := newPromotionCrashFixture(t, fault.lockBeforeStage)
			engine := NewPromotionEngine(reg, nil)
			for _, phase := range []PromotionPhase{PromotionQueued, PromotionStaged, PromotionInstalled} {
				promotion, err := reg.GetPromotion(t.Context(), f.projectID)
				testutil.FailErr(t, "read promotion", err)
				if promotion.Phase != phase {
					t.Fatalf("phase = %s want %s", promotion.Phase, phase)
				}
				switch phase {
				case PromotionQueued:
					err = engine.stage(t.Context(), promotion)
				case PromotionStaged:
					err = engine.install(t.Context(), promotion)
				case PromotionInstalled:
					_, err = engine.commit(t.Context(), promotion)
				case PromotionCommitted:
					t.Fatalf("unexpected phase %s before cleanup", phase)
				}
				testutil.FailErr(t, "advance "+string(phase), err)
			}
			if fault.lockBeforeCleanup != nil {
				locked := fault.lockBeforeCleanup(f)
				testutil.FailErr(t, "lock "+fault.name, os.Chmod(locked, 0o500))
				t.Cleanup(func() { _ = unlockTree(filepath.Dir(f.source)) })
			}
			_, err := engine.Run(t.Context(), f.projectID)
			// Cleanup may have moved the locked folder, so unlock every draft folder.
			testutil.FailErr(t, "unlock "+fault.name, unlockTree(filepath.Dir(f.source)))
			if !errors.Is(err, os.ErrPermission) {
				t.Fatalf("cleanup error = %v want permission denied", err)
			}
			f.restart(t)
		})
	}
}
