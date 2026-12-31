package git

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/gittest"
)

func TestIndexBlobOIDPreservesTrailingSpaceInPath(t *testing.T) {
	ctx := t.Context()

	t.Run("side by side plain and trailing space paths", func(t *testing.T) {
		repo := t.TempDir()
		gittest.Init(t, repo)
		testutil.FailErr(t, "write plain file", os.WriteFile(filepath.Join(repo, "note.txt"), []byte("plain content\n"), 0o644))
		testutil.FailErr(t, "write trailing-space file", os.WriteFile(filepath.Join(repo, "note.txt "), []byte("trailing space content\n"), 0o644))
		gittest.CommitAll(t, repo, "add both files")

		entries, err := readOperationIndex(ctx, repo, hermeticOpts(0))
		testutil.FailErr(t, "read full index", err)
		wantPlain := entries[operationIndexKey{path: "note.txt", stage: 0}].oid
		wantSpaced := entries[operationIndexKey{path: "note.txt ", stage: 0}].oid
		if !validObjectID(wantPlain) || !validObjectID(wantSpaced) || wantPlain == wantSpaced {
			t.Fatalf("expected distinct valid OIDs for plain (%q) and spaced (%q)", wantPlain, wantSpaced)
		}

		mgr := &Manager{}
		gotPlain, err := mgr.IndexBlobOID(ctx, repo, "note.txt")
		testutil.FailErr(t, "IndexBlobOID plain", err)
		if gotPlain != wantPlain {
			t.Fatalf("IndexBlobOID(note.txt) = %q, want %q", gotPlain, wantPlain)
		}

		gotSpaced, err := mgr.IndexBlobOID(ctx, repo, "note.txt ")
		testutil.FailErr(t, "IndexBlobOID trailing space", err)
		if gotSpaced != wantSpaced {
			t.Fatalf("IndexBlobOID(\"note.txt \") = %q, want %q", gotSpaced, wantSpaced)
		}
	})

	t.Run("only trailing space path staged", func(t *testing.T) {
		repo := t.TempDir()
		gittest.Init(t, repo)
		testutil.FailErr(t, "write only trailing-space file", os.WriteFile(filepath.Join(repo, "only.txt "), []byte("only space\n"), 0o644))
		gittest.CommitAll(t, repo, "add spaced file")

		entries, err := readOperationIndex(ctx, repo, hermeticOpts(0))
		testutil.FailErr(t, "read full index", err)
		wantSpaced := entries[operationIndexKey{path: "only.txt ", stage: 0}].oid
		if !validObjectID(wantSpaced) {
			t.Fatalf("expected valid OID for spaced path, got %q", wantSpaced)
		}

		mgr := &Manager{}
		gotSpaced, err := mgr.IndexBlobOID(ctx, repo, "only.txt ")
		testutil.FailErr(t, "IndexBlobOID trailing space only", err)
		if gotSpaced != wantSpaced {
			t.Fatalf("IndexBlobOID(\"only.txt \") = %q, want %q", gotSpaced, wantSpaced)
		}

		gotPlain, err := mgr.IndexBlobOID(ctx, repo, "only.txt")
		testutil.FailErr(t, "IndexBlobOID unindexed plain name", err)
		if gotPlain != "" {
			t.Fatalf("IndexBlobOID(only.txt) = %q, want empty", gotPlain)
		}
	})
}
