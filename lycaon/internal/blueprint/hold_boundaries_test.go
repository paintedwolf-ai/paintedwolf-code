package blueprint

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

func TestFileStoreRenameEscapeBoundaries(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	store := NewFileStore(func(context.Context, string) (string, error) { return root, nil })

	// Seed one valid convention file under .paintedwolf/blueprints/.
	fromRel := ".paintedwolf/blueprints/a.md"
	toRel := ".paintedwolf/blueprints/b.md"
	testutil.FailErr(t, "mkdir blueprints", os.MkdirAll(filepath.Join(root, ".paintedwolf", "blueprints"), 0o755))
	testutil.FailErr(t, "write a.md", os.WriteFile(filepath.Join(root, filepath.FromSlash(fromRel)), []byte("# A\n"), 0o644))

	// Negative: traversal and non-blueprint paths rejected before touching disk.
	for _, tc := range []struct{ from, to string }{
		{"../outside.md", toRel},
		{fromRel, "../escape.md"},
		{fromRel, "/tmp/abs.md"},
		{fromRel, "README.md"},
	} {
		if err := store.Rename(ctx, "proj", tc.from, tc.to); !errors.Is(err, ErrInvalidBlueprintPath) {
			t.Fatalf("Rename(%q -> %q) err = %v, want ErrInvalidBlueprintPath", tc.from, tc.to, err)
		}
	}

	// Negative: missing source returns ErrNotFound.
	if err := store.Rename(ctx, "proj", ".paintedwolf/blueprints/missing.md", toRel); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Rename missing err = %v, want ErrNotFound", err)
	}

	// Positive: valid rename succeeds, and renaming onto taken destination returns ErrPathTaken.
	testutil.FailErr(t, "valid Rename", store.Rename(ctx, "proj", fromRel, toRel))
	if _, err := os.Stat(filepath.Join(root, filepath.FromSlash(toRel))); err != nil {
		t.Fatalf("renamed target missing: %v", err)
	}
	testutil.FailErr(t, "recreate a.md", os.WriteFile(filepath.Join(root, filepath.FromSlash(fromRel)), []byte("# A2\n"), 0o644))
	if err := store.Rename(ctx, "proj", fromRel, toRel); !errors.Is(err, ErrPathTaken) {
		t.Fatalf("Rename onto existing err = %v, want ErrPathTaken", err)
	}
}
