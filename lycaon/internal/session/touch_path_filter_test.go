package session

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func TestTouchPathAppliesToProjectGlobPrefixBeforeDoubleStar(t *testing.T) {
	dir := t.TempDir()
	for _, rel := range []string{
		"packages/app/index.ts",
		"docs/guide.md",
	} {
		abs := filepath.Join(dir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", rel, err)
		}
		if err := os.WriteFile(abs, []byte("ok\n"), 0o644); err != nil {
			t.Fatalf("write %s: %v", rel, err)
		}
	}

	if !TouchPathAppliesToProject(dir, "packages/*/**") {
		t.Fatal("expected packages/*/** to match packages/app/index.ts")
	}
	if TouchPathAppliesToProject(dir, "packages/*/src/**") {
		t.Fatal("expected packages/*/src/** not to match when no src directory exists")
	}
	if !TouchPathAppliesToProject(dir, "docs/**") {
		t.Fatal("expected literal prefix docs/** to match existing docs directory")
	}
	if TouchPathAppliesToProject(dir, "missing/**") {
		t.Fatal("expected missing/** not to match")
	}

	got := FilterTouchPathsForProject(dir, []string{"packages/*/**", "missing/*/**", "docs/**"})
	want := []string{"packages/*/**", "docs/**"}
	if !slices.Equal(got, want) {
		t.Fatalf("FilterTouchPathsForProject = %v want %v", got, want)
	}
}
