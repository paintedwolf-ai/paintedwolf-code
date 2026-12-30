package fspath_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestRootMatcherBoundariesWhitespaceAndAliases(t *testing.T) {
	base := t.TempDir()
	root := filepath.Join(base, "store")
	nested := filepath.Join(root, "projects", "p1")
	sibling := filepath.Join(base, "store-other")
	trailingSpace := filepath.Join(base, "store ")
	for _, dir := range []string{root, nested, sibling, trailingSpace} {
		testutil.FailErr(t, "mkdir", os.MkdirAll(dir, 0o755))
	}

	if !fspath.NewRootMatcher("").Empty() || !fspath.NewRootMatcher(".").Empty() {
		t.Fatal("empty and dot roots must produce an empty matcher")
	}

	m := fspath.NewRootMatcher(root)
	if !m.Contains(root) {
		t.Fatalf("expected exact root %q to match", root)
	}
	if !m.Contains(nested) {
		t.Fatalf("expected nested path %q to match", nested)
	}
	if m.Contains(sibling) {
		t.Fatalf("sibling prefix %q must not match %q", sibling, root)
	}
	if m.Contains(trailingSpace) {
		t.Fatalf("whitespace-distinct directory %q must not match %q", trailingSpace, root)
	}

	if !m.Contains(filepath.ToSlash(nested)) || m.Contains(filepath.ToSlash(sibling)) {
		t.Fatal("canonical and native separators disagree about a descendant")
	}
}

func TestRootMatcherResolvesAlias(t *testing.T) {
	base := t.TempDir()
	root := filepath.Join(base, "store")
	nested := filepath.Join(root, "projects", "p1")
	sibling := filepath.Join(base, "store-other")
	testutil.FailErr(t, "nested", os.MkdirAll(nested, 0700))
	link := filepath.Join(base, "store-link")
	testutil.FailErr(t, "symlink", os.Symlink(root, link))
	linkMatcher := fspath.NewRootMatcher(link)
	if !linkMatcher.Contains(fspath.CanonicalPath(nested)) {
		t.Fatalf("symlink matcher for %q failed to match canonical nested path", link)
	}
	if linkMatcher.Contains(fspath.CanonicalPath(sibling)) {
		t.Fatalf("symlink matcher for %q unexpectedly matched sibling", link)
	}
}
