package privategit

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/gittest"
)

func TestImportRepositoryObjectsCancelledContextIsNotCorruptStore(t *testing.T) {
	t.Parallel()
	storeRoot := filepath.Join(t.TempDir(), "retained-store")
	store, err := NewRetainedObjectStoreContext(t.Context(), storeRoot)
	testutil.FailErr(t, "open retained object store", err)

	srcRepo := t.TempDir()
	testutil.FailErr(t, "write file", os.WriteFile(filepath.Join(srcRepo, "a.txt"), []byte("hello\n"), 0o644))
	gittest.InitCommit(t, srcRepo, "seed")
	tipOID := strings.TrimSpace(gittest.Run(t, srcRepo, "rev-parse", "HEAD"))
	srcObjects := filepath.Join(srcRepo, ".git", "objects")

	// First import succeeds so objects are present in the store.
	_, _, err = store.ImportRepositoryObjects(t.Context(), []string{srcObjects}, []string{tipOID})
	testutil.FailErr(t, "initial import", err)

	// Re-importing with a cancelled context (both with sources and directly at connectivity
	// verification with empty sources) must preserve context.Canceled and never report
	// ErrCorruptObjectStore.
	for _, tc := range []struct {
		name    string
		sources []string
	}{
		{name: "with-sources", sources: []string{srcObjects}},
		{name: "connectivity-check-only", sources: nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			cctx, cancel := context.WithCancel(t.Context())
			cancel()

			_, _, err := store.ImportRepositoryObjects(cctx, tc.sources, []string{tipOID})
			if err == nil {
				t.Fatalf("%s: expected cancelled error, got nil", tc.name)
			}
			if errors.Is(err, ErrCorruptObjectStore) {
				t.Fatalf("%s: cancelled context must not become ErrCorruptObjectStore: %v", tc.name, err)
			}
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("%s: err = %v, want context.Canceled", tc.name, err)
			}
		})
	}
}
