// Command codegen-released-inventory derives the embedded frozen tool inventory
// JSON deterministically from a pinned git release tag (default v1.0.2).
package main

import (
	"bytes"
	"context"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/lycaon/lycaon/internal/toolcontract"
)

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
	repo := flags.String("repo", "", "repository root containing the release tag (default: git top-level)")
	out := flags.String("out", "", "output path for released inventory JSON")
	check := flags.Bool("check", false, "exit non-zero if output differs from pinned release sources")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if strings.TrimSpace(*tag) == "" {
		return fmt.Errorf("--tag is required")
	}
	if strings.TrimSpace(*out) == "" {
		return fmt.Errorf("--out is required")
	}

	repoRoot := strings.TrimSpace(*repo)
	if repoRoot == "" {
		raw, err := gitOutput(ctx, "", "rev-parse", "--show-toplevel")
		if err != nil {
			return fmt.Errorf("locate git repository: %w", err)
		}
		repoRoot = strings.TrimSpace(string(raw))
	}

	commitRaw, err := gitOutput(ctx, repoRoot, "rev-parse", "--verify", *tag+"^{commit}")
	if err != nil {
		return fmt.Errorf("resolve %s commit: %w", *tag, err)
	}
	treeRaw, err := gitOutput(ctx, repoRoot, "rev-parse", "--verify", *tag+"^{tree}")
	if err != nil {
		return fmt.Errorf("resolve %s tree: %w", *tag, err)
	}
	commit := strings.TrimSpace(string(commitRaw))
	tree := strings.TrimSpace(string(treeRaw))

	paths := toolcontract.ReleasedV102SourcePaths()
	inputs := make([]toolcontract.ReleasedInventoryInput, 0, len(paths))
	for _, rel := range paths {
		raw, err := gitOutput(ctx, repoRoot, "show", *tag+":"+rel)
		if err != nil {
			return fmt.Errorf("read %s:%s: %w", *tag, rel, err)
		}
		inputs = append(inputs, toolcontract.ReleasedInventoryInput{Path: rel, Content: raw})
	}

	doc, err := toolcontract.DeriveReleasedInventory(*tag, *tag, commit, tree, inputs)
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
