// Command codegen-released-inventory derives and verifies the embedded frozen
// tool inventory JSON deterministically from a pinned git release tag.
package main

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/lycaon/lycaon/internal/toolcontract"
)

var (
	// ErrTagTargetMismatch reports that the resolved git tag does not point to
	// the expected pinned commit and tree.
	ErrTagTargetMismatch = errors.New("release tag target mismatch")

	// ErrSourceUnavailable reports that the pinned release tag or one of its
	// required source files could not be read from git.
	ErrSourceUnavailable = errors.New("release source unavailable")
)

// TagTargetMismatchError details an expected-vs-actual tag commit/tree mismatch.
type TagTargetMismatchError struct {
	Tag            string
	ExpectedCommit string
	ActualCommit   string
	ExpectedTree   string
	ActualTree     string
}

func (e *TagTargetMismatchError) Error() string {
	return fmt.Sprintf("%s: tag %q resolved to commit=%s tree=%s, want commit=%s tree=%s",
		ErrTagTargetMismatch, e.Tag, e.ActualCommit, e.ActualTree, e.ExpectedCommit, e.ExpectedTree)
}

func (e *TagTargetMismatchError) Unwrap() error { return ErrTagTargetMismatch }

// SourceUnavailableError details a missing or unreadable git release object.
type SourceUnavailableError struct {
	Ref  string
	Path string
	Err  error
}

func (e *SourceUnavailableError) Error() string {
	if e.Path == "" {
		return fmt.Sprintf("%s: ref %q: %v", ErrSourceUnavailable, e.Ref, e.Err)
	}
	return fmt.Sprintf("%s: %s:%s: %v", ErrSourceUnavailable, e.Ref, e.Path, e.Err)
}

func (e *SourceUnavailableError) Unwrap() error { return ErrSourceUnavailable }

func main() {
	if err := run(context.Background(), os.Args[1:], os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run(ctx context.Context, args []string, stdout io.Writer) error {
	flags := flag.NewFlagSet("codegen-released-inventory", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	tag := flags.String("tag", toolcontract.ReleasedV102Tag, "pinned git release tag")
	expectedCommitFlag := flags.String("expected-commit", "", "expected commit OID for --tag (defaults to pinned v1.0.2 commit when --tag=v1.0.2)")
	expectedTreeFlag := flags.String("expected-tree", "", "expected tree OID for --tag (defaults to pinned v1.0.2 tree when --tag=v1.0.2)")
	repo := flags.String("repo", "", "repository root containing the release tag (default: git top-level)")
	out := flags.String("out", "", "output path for released inventory JSON")
	check := flags.Bool("check", false, "exit non-zero if output differs from pinned release sources")
	if err := flags.Parse(args); err != nil {
		return err
	}
	releaseTag := strings.TrimSpace(*tag)
	if releaseTag == "" {
		return fmt.Errorf("--tag is required")
	}
	if strings.TrimSpace(*out) == "" {
		return fmt.Errorf("--out is required")
	}

	expectedCommit := strings.TrimSpace(*expectedCommitFlag)
	expectedTree := strings.TrimSpace(*expectedTreeFlag)
	if releaseTag == toolcontract.ReleasedV102Tag {
		if expectedCommit == "" {
			expectedCommit = toolcontract.ReleasedV102Commit
		}
		if expectedTree == "" {
			expectedTree = toolcontract.ReleasedV102Tree
		}
	}
	if expectedCommit == "" || expectedTree == "" {
		return fmt.Errorf("--expected-commit and --expected-tree are required for tag %q", releaseTag)
	}

	repoRoot := strings.TrimSpace(*repo)
	if repoRoot == "" {
		raw, err := gitOutput(ctx, "", "rev-parse", "--show-toplevel")
		if err != nil {
			return &SourceUnavailableError{Ref: releaseTag, Err: err}
		}
		repoRoot = strings.TrimSpace(string(raw))
	}

	commitRaw, err := gitOutput(ctx, repoRoot, "rev-parse", "--verify", "refs/tags/"+releaseTag+"^{commit}")
	if err != nil {
		return &SourceUnavailableError{Ref: "refs/tags/" + releaseTag, Err: err}
	}
	treeRaw, err := gitOutput(ctx, repoRoot, "rev-parse", "--verify", "refs/tags/"+releaseTag+"^{tree}")
	if err != nil {
		return &SourceUnavailableError{Ref: "refs/tags/" + releaseTag, Err: err}
	}
	commit := strings.TrimSpace(string(commitRaw))
	tree := strings.TrimSpace(string(treeRaw))

	// Verify pinned tag, commit, and tree identity before reading inputs or writing.
	if commit != expectedCommit || tree != expectedTree {
		return &TagTargetMismatchError{
			Tag:            releaseTag,
			ExpectedCommit: expectedCommit,
			ActualCommit:   commit,
			ExpectedTree:   expectedTree,
			ActualTree:     tree,
		}
	}

	// Read inputs by the verified commit OID rather than the mutable tag name.
	paths := toolcontract.ReleasedV102SourcePaths()
	inputs := make([]toolcontract.ReleasedInventoryInput, 0, len(paths))
	for _, rel := range paths {
		raw, err := gitOutput(ctx, repoRoot, "show", commit+":"+rel)
		if err != nil {
			return &SourceUnavailableError{Ref: commit, Path: rel, Err: err}
		}
		inputs = append(inputs, toolcontract.ReleasedInventoryInput{Path: rel, Content: raw})
	}

	doc, err := toolcontract.DeriveReleasedInventory(releaseTag, releaseTag, commit, tree, inputs)
	if err != nil {
		return err
	}
	body, err := toolcontract.MarshalReleasedInventory(doc)
	if err != nil {
		return err
	}

	if *check {
		existing, err := os.ReadFile(*out) // #nosec G304 -- caller-specified artifact path
		if err != nil || !bytes.Equal(existing, body) {
			return fmt.Errorf("stale %s — regenerate with go generate ./internal/toolcontract", *out)
		}
		_, err = fmt.Fprintln(stdout, "released-inventory codegen OK")
		return err
	}

	if err := os.MkdirAll(filepath.Dir(*out), 0o750); err != nil {
		return err
	}
	if err := os.WriteFile(*out, body, 0o600); err != nil { // #nosec G306 -- generated artifact
		return err
	}
	_, err = fmt.Fprintln(stdout, "wrote", *out)
	return err
}

func gitOutput(ctx context.Context, dir string, args ...string) ([]byte, error) {
	cmdArgs := make([]string, 0, len(args)+2)
	if dir != "" {
		cmdArgs = append(cmdArgs, "-C", dir)
	}
	cmdArgs = append(cmdArgs, args...)
	cmd := exec.CommandContext(ctx, "git", cmdArgs...) // #nosec G204 -- fixed git binary with repository arguments
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("git %s: %w", strings.Join(args, " "), err)
	}
	return out, nil
}
