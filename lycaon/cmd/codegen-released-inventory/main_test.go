package main

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/toolcontract"
)

func TestCodegenReleasedInventoryRoundTripAndCheck(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	repo := t.TempDir()

	paths := toolcontract.ReleasedV102SourcePaths()
	files := map[string]string{
		paths[0]: "tools:\n  - handoff_reserve\n  - state_update\n",
		paths[1]: "native:\n  filesystem:\n    - read\n    - write\n",
		paths[2]: `{"format_version":1,"vocabularies":{"tools":{}}}` + "\n",
	}
	for rel, content := range files {
		full := filepath.Join(repo, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o750); err != nil {
			t.Fatalf("mkdir %s: %v", full, err)
		}
		if err := os.WriteFile(full, []byte(content), 0o600); err != nil {
			t.Fatalf("write %s: %v", full, err)
		}
	}

	mustGit(t, ctx, repo, "init", "-q")
	mustGit(t, ctx, repo, "config", "user.name", "Test")
	mustGit(t, ctx, repo, "config", "user.email", "test@example.com")
	mustGit(t, ctx, repo, "add", ".")
	mustGit(t, ctx, repo, "commit", "-q", "-m", "v1.0.2 fixture")
	mustGit(t, ctx, repo, "tag", "v1.0.2")

	outPath := filepath.Join(t.TempDir(), "released_v102_inventory.json")
	var stdout bytes.Buffer
	if err := run(ctx, []string{"--repo", repo, "--tag", "v1.0.2", "--out", outPath}, &stdout); err != nil {
		t.Fatalf("run generate: %v", err)
	}
	first, err := os.ReadFile(outPath)
	if err != nil {
		t.Fatalf("read generated output: %v", err)
	}

	// Second run is byte-for-byte deterministic, and --check succeeds.
	stdout.Reset()
	if err := run(ctx, []string{"--repo", repo, "--tag", "v1.0.2", "--out", outPath}, &stdout); err != nil {
		t.Fatalf("run regenerate: %v", err)
	}
	second, err := os.ReadFile(outPath)
	if err != nil {
		t.Fatalf("read regenerated output: %v", err)
	}
	if !bytes.Equal(first, second) {
		t.Fatal("generator output is not deterministic")
	}
	stdout.Reset()
	if err := run(ctx, []string{"--repo", repo, "--tag", "v1.0.2", "--out", outPath, "--check"}, &stdout); err != nil {
		t.Fatalf("run --check (clean): %v", err)
	}

	// Editing the generated artifact without changing the pinned tag fails --check.
	edited := bytes.Replace(first, []byte(`"write"`), []byte(`"write_edited"`), 1)
	if err := os.WriteFile(outPath, edited, 0o600); err != nil {
		t.Fatalf("write edited artifact: %v", err)
	}
	if err := run(ctx, []string{"--repo", repo, "--tag", "v1.0.2", "--out", outPath, "--check"}, &stdout); err == nil {
		t.Fatal("run --check accepted tampered artifact")
	}
}

func mustGit(t *testing.T, ctx context.Context, dir string, args ...string) {
	t.Helper()
	cmd := exec.CommandContext(ctx, "git", append([]string{"-C", dir}, args...)...)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %s failed: %v\n%s", strings.Join(args, " "), err, out)
	}
}
