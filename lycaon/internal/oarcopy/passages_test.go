package oarcopy

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/config"
)

func TestLoadPassagesReloadsMutableSourceOnEditBreakAndRepair(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, filepath.FromSlash(string(config.PolicyPassages)))
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	write := func(body string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatalf("write passages: %v", err)
		}
	}

	write("paintedwolf.sample_passage: \"first version\"\n")
	restore := config.UseFS(os.DirFS(dir))
	t.Cleanup(restore)

	got, err := LoadPassages()
	if err != nil {
		t.Fatalf("initial LoadPassages: %v", err)
	}
	if got["paintedwolf.sample_passage"] != "first version" {
		t.Fatalf("initial passage = %q, want %q", got["paintedwolf.sample_passage"], "first version")
	}

	write("paintedwolf.sample_passage: \"edited version\"\n")
	got, err = LoadPassages()
	if err != nil {
		t.Fatalf("edited LoadPassages: %v", err)
	}
	if got["paintedwolf.sample_passage"] != "edited version" {
		t.Fatalf("edited passage = %q, want %q", got["paintedwolf.sample_passage"], "edited version")
	}

	write("invalid_namespace: \"missing prefix\"\n")
	got, err = LoadPassages()
	if err == nil {
		t.Fatalf("expected error on broken passages, got %v", got)
	}
	if got != nil {
		t.Fatalf("expected nil passages on read/parse error, got %v", got)
	}

	write("paintedwolf.sample_passage: \"repaired version\"\n")
	got, err = LoadPassages()
	if err != nil {
		t.Fatalf("repaired LoadPassages: %v", err)
	}
	if got["paintedwolf.sample_passage"] != "repaired version" {
		t.Fatalf("repaired passage = %q, want %q", got["paintedwolf.sample_passage"], "repaired version")
	}
}
