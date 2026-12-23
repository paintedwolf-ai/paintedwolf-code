package search

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/sourcecatalog"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestCodeIndexSelectionsBoundary(t *testing.T) {
	ctx := context.Background()
	rootDir := t.TempDir()
	testutil.FailErr(t, "mkdir pkg", os.MkdirAll(filepath.Join(rootDir, "pkg"), 0o755))
	testutil.FailErr(t, "write file", os.WriteFile(filepath.Join(rootDir, "pkg", "a.go"), []byte("package pkg\n"), 0o644))

	cat := sourcecatalog.New()
	root := CodeRoot{Path: rootDir}

	// Negative: absolute paths, globs, and .. traversal are filtered out (never produce lazy subtree selections).
	flags := MatchFlags{
		Include: []string{
			"/etc/passwd",
			"../outside",
			"pkg/../escape",
			"pkg/*.go",
			".",
		},
	}
	sels := codeIndexSelections(ctx, cat, root, nil, flags, false)
	if len(sels) != 1 || len(sels[0].paths) != 0 || sels[0].include {
		t.Fatalf("codeIndexSelections(unsafe flags) = %+v, want single default selection with no paths", sels)
	}

	// Positive: include=true returns single include selection without probing filesystem paths.
	incSels := codeIndexSelections(ctx, cat, root, nil, flags, true)
	if len(incSels) != 1 || !incSels[0].include {
		t.Fatalf("codeIndexSelections(include=true) = %+v, want [{include:true}]", incSels)
	}
}
