package sandbox

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/config"
	"github.com/lycaon/lycaon/config/configtest"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestScopesKeepLiteralNamesDistinct(t *testing.T) {
	root := t.TempDir()
	files := []string{"a", "a ", " a", "a\t", "dir/a", "dir /a", " dir/a"}
	for _, name := range files {
		full := filepath.Join(root, name)
		testutil.FailErr(t, "create parent", os.MkdirAll(filepath.Dir(full), 0o700))
		testutil.FailErr(t, "create file", os.WriteFile(full, []byte(name), 0o600))
	}
	ctx := t.Context()
	for _, selected := range files {
		patterns := []string{selected}
		b := NewBoundary(Config{ProjectRootRequired: true}, []ToolProfile{{
			ID: "one", ReadGlobs: patterns, WriteGlobs: patterns,
		}})
		scope, err := b.CompileReadScope(ctx, root, "one")
		testutil.FailErr(t, "compile read scope", err)
		denied := PathScope{Deny: patterns, Write: []string{"**"}}
		for _, name := range files {
			want := selected == name
			read := b.AssertReadScope(ctx, root, name, "one") == nil
			write := b.AssertWriteScope(ctx, root, name, "one") == nil
			listed := scope.Filter(name, false)
			blocked := CheckWriteInScope(denied, "one", name) != nil
			if read != want || write != want || listed != want || blocked != want {
				t.Errorf("selected %q, file %q: read=%v write=%v listed=%v deny=%v, want all %v", selected, name, read, write, listed, blocked, want)
			}
		}
		for _, dir := range []string{"dir", "dir ", " dir"} {
			if got, want := scope.Filter(dir, true), filepath.Dir(selected) == dir; got != want {
				t.Errorf("selected %q: traversal of %q = %v, want %v", selected, dir, got, want)
			}
		}
	}
}

func TestAuthoredScopePaddingIsSeparateFromNames(t *testing.T) {
	configtest.Overlay(t, map[config.Rel]string{
		config.PathScopes: "scopes:\n  one: {read: [' a '], write: [' ** '], deny: [' a ']}\n",
	})
	scopes, err := LoadPathScopes()
	testutil.FailErr(t, "load scopes", err)
	scope := scopes["one"]
	b := NewBoundary(Config{}, []ToolProfile{{ID: "one", ReadGlobs: scope.Read}})
	for _, name := range []string{"a", " a ", "a "} {
		read := b.AssertReadGlobs(t.Context(), name, "one") == nil
		write := CheckWriteInScope(scope, "one", name) == nil
		if read != (name == "a") || write == read {
			t.Errorf("file %q: read=%v write=%v", name, read, write)
		}
	}
}
