package persistence

import (
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/localdata"
	"github.com/lycaon/lycaon/internal/testutil"
)

// Every directory a store reset clears holds work the store describes. Without
// the store, none of it may be opened over.
func TestStoreLossIsRefusedOverEveryStoreCoupledDirectory(t *testing.T) {
	stores := map[string]func(t *testing.T, path string){
		"missing": func(*testing.T, string) {},
		"empty": func(t *testing.T, path string) {
			testutil.FailErr(t, "write empty store", os.WriteFile(path, nil, 0o600))
		},
	}
	for name, seedStore := range stores {
		for _, dir := range localdata.StoreResetRecoveryRelDirs() {
			t.Run(name+"/"+dir, func(t *testing.T) {
				root := t.TempDir()
				path := filepath.Join(root, "store.db")
				work := filepath.Join(root, dir, "one", "work")
				testutil.FailErr(t, "create directory", os.MkdirAll(filepath.Dir(work), 0o700))
				testutil.FailErr(t, "write work", os.WriteFile(work, []byte("kept"), 0o600))
				seedStore(t, path)

				resources := &trackedResources{}
				err := (&Runtime{}).Open(t.Context(), path, nil, slog.Default(), resources)
				defer resources.release(t)
				var refused *db.StoreIncompatibleError
				if !errors.As(err, &refused) || refused.Reason != db.RecoveryReasonIntegrityFailed {
					t.Fatalf("open = %v, want the integrity recovery", err)
				}
				if info, err := os.Stat(path); err == nil && info.Size() != 0 {
					t.Fatal("a new store was created over existing work")
				}
				body, err := os.ReadFile(work)
				testutil.FailErr(t, "read work", err)
				if string(body) != "kept" {
					t.Fatalf("work = %q", body)
				}
			})
		}
	}
}

// Directories an earlier start created, and configuration that outlives a
// store, are no evidence of a lost one.
func TestAStoreIsCreatedWhereNoWorkExists(t *testing.T) {
	root := t.TempDir()
	for _, dir := range localdata.StoreResetRecoveryRelDirs() {
		testutil.FailErr(t, "create "+dir, os.MkdirAll(filepath.Join(root, dir, "empty"), 0o700))
	}
	testutil.FailErr(t, "write settings", os.WriteFile(filepath.Join(root, "settings.yaml"), []byte("{}\n"), 0o600))

	runtime := &Runtime{}
	resources := &trackedResources{}
	testutil.FailErr(t, "open", runtime.Open(t.Context(), filepath.Join(root, "store.db"), nil, slog.Default(), resources))
	defer resources.release(t)
	if runtime.Database == nil {
		t.Fatal("no store was opened")
	}
}
