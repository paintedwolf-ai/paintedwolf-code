package fileoutline_test

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/fileoutline"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestBuildPackageJSONNestedDependencyKeys(t *testing.T) {
	dir := t.TempDir()
	src := `{
  "name": "demo",
  "scripts": {"test": "vitest"},
  "dependencies": {"solid-js": "^1.0.0", "vite": "^5.0.0"},
  "devDependencies": {"typescript": "^5.0.0"}
}`
	testutil.FailErr(t, "write", os.WriteFile(filepath.Join(dir, "package.json"), []byte(src), 0o644))
	out, err := fileoutline.Build(context.Background(), dir, "package.json")
	testutil.FailErr(t, "Build", err)
	names := map[string]bool{}
	for _, s := range out.Symbols {
		names[s.Name] = true
	}
	for _, want := range []string{
		"name", "scripts", "dependencies", "devDependencies",
		"dependencies.solid-js", "dependencies.vite", "devDependencies.typescript",
	} {
		if !names[want] {
			t.Fatalf("missing symbol %q in %v", want, names)
		}
	}
}

func TestBuildYAMLTopLevelAndNestedKeys(t *testing.T) {
	dir := t.TempDir()
	src := "name: demo\nlogging:\n  level: info\n  format: json\n"
	testutil.FailErr(t, "write", os.WriteFile(filepath.Join(dir, "config.yaml"), []byte(src), 0o644))
	out, err := fileoutline.Build(context.Background(), dir, "config.yaml")
	testutil.FailErr(t, "Build", err)
	names := map[string]bool{}
	for _, s := range out.Symbols {
		names[s.Name] = true
	}
	for _, want := range []string{"name", "logging", "logging.level", "logging.format"} {
		if !names[want] {
			t.Fatalf("missing symbol %q in %v", want, names)
		}
	}
}

func TestAnalyzeTextSmallGoSnippet(t *testing.T) {
	src := []byte("package main\n\nfunc Hello() {}\n")
	out := fileoutline.AnalyzeText(context.Background(), "snippet.go", src)
	if len(out.Symbols) == 0 {
		t.Fatalf("expected symbols for go snippet, got %+v", out)
	}
}

// The same names repeat in every group, as in translations, CI and lock files.
func TestConfigOutlineKeepsFirstKeysAtTheirOwnLines(t *testing.T) {
	groups := []string{"en", "de", "fr", "es", "it", "pt", "nl", "sv"}
	files := map[string]struct{ open, group, key, end, close string }{
		"settings.yaml": {group: "%s:\n", key: "  %s: value\n"},
		"settings.json": {open: "{\n", group: "%q: {\n", key: "  %q: \"a: {b}\",\n", end: "  \"last\": [{\"en\": 1}]\n},\n", close: "\"end\": 1}\n"},
	}
	for file, form := range files {
		t.Run(file, func(t *testing.T) {
			var text strings.Builder
			var tops, nested []string
			line := 1
			write := func(part string) { text.WriteString(part); line += strings.Count(part, "\n") }
			write(form.open)
			for _, group := range groups {
				tops = append(tops, fmt.Sprintf("%s:%d", group, line))
				write(fmt.Sprintf(form.group, group))
				for key := range 12 {
					name := fmt.Sprintf("key_%02d", key)
					nested = append(nested, fmt.Sprintf("%s.%s:%d", group, name, line))
					write(fmt.Sprintf(form.key, name))
				}
				if form.end != "" {
					nested = append(nested, fmt.Sprintf("%s.last:%d", group, line))
				}
				write(form.end)
			}
			write(form.close)
			var gotTops, gotNested []string
			for _, symbol := range fileoutline.AnalyzeText(t.Context(), file, []byte(text.String())).Symbols {
				at := fmt.Sprintf("%s:%d", symbol.Name, symbol.Line)
				if slices.Contains(tops, at) {
					gotTops = append(gotTops, at)
				}
				if strings.Contains(symbol.Name, ".") {
					gotNested = append(gotNested, at)
				}
			}
			if !slices.Equal(gotTops, tops) {
				t.Errorf("groups = %v, want %v", gotTops, tops)
			}
			if len(gotNested) == 0 || len(gotNested) == len(nested) || !slices.Equal(gotNested, nested[:len(gotNested)]) {
				t.Errorf("nested keys = %v, want the first ones of %v", gotNested, nested)
			}
		})
	}
}
