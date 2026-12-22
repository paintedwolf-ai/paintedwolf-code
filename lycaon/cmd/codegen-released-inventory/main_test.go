package main

import (
	"bytes"
	"context"
	"errors"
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
	writeFixtureFiles(t, repo, files)

	mustGit(t, ctx, repo, "init", "-q")
	mustGit(t, ctx, repo, "config", "user.name", "Test")
	mustGit(t, ctx, repo, "config", "user.email", "test@example.com")
	mustGit(t, ctx, repo, "add", ".")
	mustGit(t, ctx, repo, "commit", "-q", "-m", "v1.0.2 fixture")
	mustGit(t, ctx, repo, "tag", "v1.0.2")

	commit := mustGitOutput(t, ctx, repo, "rev-parse", "v1.0.2^{commit}")
	tree := mustGitOutput(t, ctx, repo, "rev-parse", "v1.0.2^{tree}")

	outPath := filepath.Join(t.TempDir(), "released_v102_inventory.json")
	baseArgs := []string{
		"--repo", repo,
		"--tag", "v1.0.2",
		"--expected-commit", commit,
		"--expected-tree", tree,
		"--out", outPath,
	}

	var stdout bytes.Buffer
	if err := run(ctx, baseArgs, &stdout); err != nil {
		t.Fatalf("run generate: %v", err)
	}
	first, err := os.ReadFile(outPath)
	if err != nil {
		t.Fatalf("read generated output: %v", err)
	}

	// Second run is byte-for-byte deterministic, and --check succeeds.
	stdout.Reset()
	if err := run(ctx, baseArgs, &stdout); err != nil {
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
	if err := run(ctx, append(baseArgs, "--check"), &stdout); err != nil {
		t.Fatalf("run --check (clean): %v", err)
	}

	// Editing the generated artifact without changing the pinned tag fails --check.
	edited := bytes.Replace(first, []byte(`"write"`), []byte(`"write_edited"`), 1)
	if err := os.WriteFile(outPath, edited, 0o600); err != nil {
		t.Fatalf("write edited artifact: %v", err)
	}
	if err := run(ctx, append(baseArgs, "--check"), &stdout); err == nil {
		t.Fatal("run --check accepted tampered artifact")
	}
}

func TestCodegenReleasedInventoryRejectsWrongTagTargetWithoutMutatingArtifact(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	repo := t.TempDir()

	paths := toolcontract.ReleasedV102SourcePaths()
	writeFixtureFiles(t, repo, map[string]string{
		paths[0]: "tools:\n  - handoff_reserve\n",
		paths[1]: "native:\n  filesystem:\n    - read\n",
		paths[2]: `{"format_version":1,"vocabularies":{"tools":{}}}` + "\n",
	})

	mustGit(t, ctx, repo, "init", "-q")
	mustGit(t, ctx, repo, "config", "user.name", "Test")
	mustGit(t, ctx, repo, "config", "user.email", "test@example.com")
	mustGit(t, ctx, repo, "add", ".")
	mustGit(t, ctx, repo, "commit", "-q", "-m", "v1.0.2 fixture")
	mustGit(t, ctx, repo, "tag", "v1.0.2")

	expectedCommit := mustGitOutput(t, ctx, repo, "rev-parse", "v1.0.2^{commit}")
	expectedTree := mustGitOutput(t, ctx, repo, "rev-parse", "v1.0.2^{tree}")

	outPath := filepath.Join(t.TempDir(), "released_v102_inventory.json")
	original := []byte("original-sentinel-artifact\n")
	if err := os.WriteFile(outPath, original, 0o600); err != nil {
		t.Fatalf("write sentinel artifact: %v", err)
	}

	// Move the tag to a different commit.
	writeFixtureFiles(t, repo, map[string]string{
		paths[0]: "tools:\n  - handoff_reserve\n  - unexpected_tool\n",
	})
	mustGit(t, ctx, repo, "add", ".")
	mustGit(t, ctx, repo, "commit", "-q", "-m", "moved tag commit")
	mustGit(t, ctx, repo, "tag", "-f", "v1.0.2")

	var stdout bytes.Buffer
	err := run(ctx, []string{
		"--repo", repo,
		"--tag", "v1.0.2",
		"--expected-commit", expectedCommit,
		"--expected-tree", expectedTree,
		"--out", outPath,
	}, &stdout)
	if !errors.Is(err, ErrTagTargetMismatch) {
		t.Fatalf("wrong tag target err = %v, want ErrTagTargetMismatch", err)
	}
	var mismatch *TagTargetMismatchError
	if !errors.As(err, &mismatch) || mismatch.ExpectedCommit != expectedCommit || mismatch.ActualCommit == expectedCommit {
		t.Fatalf("unexpected TagTargetMismatchError: %+v", mismatch)
	}
	after, readErr := os.ReadFile(outPath)
	if readErr != nil {
		t.Fatalf("read artifact after failure: %v", readErr)
	}
	if !bytes.Equal(after, original) {
		t.Fatalf("artifact was mutated on tag target mismatch: got %q, want %q", after, original)
	}
}

func TestCodegenReleasedInventoryRejectsUnavailableInputWithoutMutatingArtifact(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	repo := t.TempDir()

	paths := toolcontract.ReleasedV102SourcePaths()
	// Omit paths[2] (schemas/agent-public-retirements.json) from the tagged tree.
	writeFixtureFiles(t, repo, map[string]string{
		paths[0]: "tools:\n  - handoff_reserve\n",
		paths[1]: "native:\n  filesystem:\n    - read\n",
	})

	mustGit(t, ctx, repo, "init", "-q")
	mustGit(t, ctx, repo, "config", "user.name", "Test")
	mustGit(t, ctx, repo, "config", "user.email", "test@example.com")
	mustGit(t, ctx, repo, "add", ".")
	mustGit(t, ctx, repo, "commit", "-q", "-m", "incomplete v1.0.2 fixture")
	mustGit(t, ctx, repo, "tag", "v1.0.2")

	commit := mustGitOutput(t, ctx, repo, "rev-parse", "v1.0.2^{commit}")
	tree := mustGitOutput(t, ctx, repo, "rev-parse", "v1.0.2^{tree}")

	outPath := filepath.Join(t.TempDir(), "released_v102_inventory.json")
	original := []byte("original-sentinel-artifact\n")
	if err := os.WriteFile(outPath, original, 0o600); err != nil {
		t.Fatalf("write sentinel artifact: %v", err)
	}

	// Missing source file in verified commit must fail with ErrSourceUnavailable.
	var stdout bytes.Buffer
	err := run(ctx, []string{
		"--repo", repo,
		"--tag", "v1.0.2",
		"--expected-commit", commit,
		"--expected-tree", tree,
		"--out", outPath,
	}, &stdout)
	if !errors.Is(err, ErrSourceUnavailable) {
		t.Fatalf("missing source file err = %v, want ErrSourceUnavailable", err)
	}
	var unavailable *SourceUnavailableError
	if !errors.As(err, &unavailable) || unavailable.Path != paths[2] || unavailable.Ref != commit {
		t.Fatalf("unexpected SourceUnavailableError: %+v", unavailable)
	}
	after, readErr := os.ReadFile(outPath)
	if readErr != nil {
		t.Fatalf("read artifact after missing-source failure: %v", readErr)
	}
	if !bytes.Equal(after, original) {
		t.Fatalf("artifact was mutated on missing input: got %q, want %q", after, original)
	}

	// Missing tag must also fail with ErrSourceUnavailable without mutating artifact.
	err = run(ctx, []string{
		"--repo", repo,
		"--tag", "v9.9.9-missing",
		"--expected-commit", commit,
		"--expected-tree", tree,
		"--out", outPath,
	}, &stdout)
	if !errors.Is(err, ErrSourceUnavailable) {
		t.Fatalf("missing tag err = %v, want ErrSourceUnavailable", err)
	}
	after, readErr = os.ReadFile(outPath)
	if readErr != nil {
		t.Fatalf("read artifact after missing-tag failure: %v", readErr)
	}
	if !bytes.Equal(after, original) {
		t.Fatalf("artifact was mutated on missing tag: got %q, want %q", after, original)
	}
}

func writeFixtureFiles(t *testing.T, repo string, files map[string]string) {
	t.Helper()
	for rel, content := range files {
		full := filepath.Join(repo, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o750); err != nil {
			t.Fatalf("mkdir %s: %v", full, err)
		}
		if err := os.WriteFile(full, []byte(content), 0o600); err != nil {
			t.Fatalf("write %s: %v", full, err)
		}
	}
}

func mustGit(t *testing.T, ctx context.Context, dir string, args ...string) {
	t.Helper()
	cmd := exec.CommandContext(ctx, "git", append([]string{"-C", dir}, args...)...)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %s failed: %v\n%s", strings.Join(args, " "), err, out)
	}
}

func mustGitOutput(t *testing.T, ctx context.Context, dir string, args ...string) string {
	t.Helper()
	cmd := exec.CommandContext(ctx, "git", append([]string{"-C", dir}, args...)...)
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("git %s failed: %v", strings.Join(args, " "), err)
	}
	return strings.TrimSpace(string(out))
}
