package native

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	nativefixture "github.com/lycaon/lycaon/internal/tools/native/internal/testfixture"
)

func TestMoveProtectedTreeUsesOneCardAndLeavesPlainFoldersQuiet(t *testing.T) {
	t.Parallel()
	writeFile := func(t *testing.T, root, rel, body string) {
		t.Helper()
		full := filepath.Join(root, filepath.FromSlash(rel))
		testutil.FailErr(t, "mkdir", os.MkdirAll(filepath.Dir(full), 0o755))
		testutil.FailErr(t, "write "+rel, os.WriteFile(full, []byte(body), 0o600))
	}

	cases := []struct {
		name      string
		setup     func(t *testing.T, root string)
		from, to  string
		wantPaths []string
	}{
		{
			name: "folder leaving protected place",
			setup: func(t *testing.T, root string) {
				writeFile(t, root, ".paintedwolf/approvals.yaml", "rules: []\n")
				writeFile(t, root, ".paintedwolf/mcp.yaml", "servers: []\n")
			},
			from: ".paintedwolf", to: "old-pw",
			wantPaths: []string{".paintedwolf/approvals.yaml", ".paintedwolf/mcp.yaml"},
		},
		{
			name: "folder arriving in protected place",
			setup: func(t *testing.T, root string) {
				writeFile(t, root, "staged/approvals.yaml", "rules: []\n")
				writeFile(t, root, "staged/mcp.yaml", "servers: []\n")
			},
			from: "staged", to: ".paintedwolf",
			wantPaths: []string{".paintedwolf/approvals.yaml", ".paintedwolf/mcp.yaml"},
		},
		{
			name: "folder replacing existing protected folder uses one card",
			setup: func(t *testing.T, root string) {
				writeFile(t, root, "staged/approvals.yaml", "rules: [new]\n")
				writeFile(t, root, ".paintedwolf/mcp.yaml", "servers: [old]\n")
			},
			from: "staged", to: ".paintedwolf",
			wantPaths: []string{".paintedwolf/approvals.yaml", ".paintedwolf/mcp.yaml"},
		},
		{
			name: "parent folder containing protected file",
			setup: func(t *testing.T, root string) {
				writeFile(t, root, "pkg/sub/AGENTS.md", "instructions\n")
				writeFile(t, root, "pkg/code.go", "package pkg\n")
			},
			from: "pkg", to: "moved-pkg",
			wantPaths: []string{"pkg/sub/AGENTS.md", "moved-pkg/sub/AGENTS.md"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			tc.setup(t, root)
			tool := &MoveTool{Boundary: &sandbox.Boundary{ProjectDir: root}}
			tctx := nativefixture.Context(root)

			// Without a reviewer, moving protected files must fail closed.
			tctx.Files.FileChangeReview = nil
			_, err := tool.Move(t.Context(), MoveInput{Pairs: []FilePair{{From: tc.from, To: tc.to}}, Directories: true}, tctx)
			var reject *toolrejection.ToolReject
			if err == nil || !toolrejection.As(err, &reject) || reject.Code != policycode.FileChangeApprovalUnavailable {
				t.Fatalf("without reviewer: err = %v, want %s", err, policycode.FileChangeApprovalUnavailable)
			}

			// With a reviewer, the entire move asks once and names every protected file.
			var calls [][]tools.FileChange
			tctx.Files.FileChangeReview = func(_ context.Context, changes []tools.FileChange) error {
				calls = append(calls, slices.Clone(changes))
				return nil
			}
			_, err = tool.Move(t.Context(), MoveInput{Pairs: []FilePair{{From: tc.from, To: tc.to}}, Directories: true}, tctx)
			testutil.FailErr(t, "move with reviewer", err)
			if len(calls) != 1 {
				t.Fatalf("FileChangeReview called %d times, want 1 card for the whole move", len(calls))
			}
			seen := map[string]bool{}
			for _, change := range calls[0] {
				for _, p := range []string{change.Path, change.FromPath} {
					if rel, relErr := filepath.Rel(root, p); relErr == nil {
						seen[filepath.ToSlash(rel)] = true
					}
				}
			}
			for _, want := range tc.wantPaths {
				if !seen[want] {
					t.Errorf("single review card omitted protected file %q; saw %v", want, seen)
				}
			}
		})
	}

	t.Run("plain folder asks nothing more than today", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		writeFile(t, root, "plain/notes.txt", "hello\n")
		tool := &MoveTool{Boundary: &sandbox.Boundary{ProjectDir: root}}
		tctx := nativefixture.Context(root)
		tctx.Files.FileChangeReview = nil
		_, err := tool.Move(t.Context(), MoveInput{Pairs: []FilePair{{From: "plain", To: "plain-moved"}}, Directories: true}, tctx)
		testutil.FailErr(t, "plain folder move without reviewer", err)
		if _, err := os.Stat(filepath.Join(root, "plain-moved", "notes.txt")); err != nil {
			t.Fatalf("plain folder not moved: %v", err)
		}
	})
}

func TestTreeMutationsRequireInspection(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	dir := filepath.Join(root, "dir")
	testutil.FailErr(t, "mkdir", os.MkdirAll(dir, 0o755))
	tctx := nativefixture.Context(root)
	tctx.Files.FileChangeReview = func(context.Context, []tools.FileChange) error { return nil }

	if err := renameAgentEntry(t.Context(), tctx, testMutationTarget(dir), testMutationTarget(filepath.Join(root, "dst")), nil, renameTreeReview{}); err == nil {
		t.Fatal("renameAgentEntry accepted an uninspected directory move")
	}
	if err := removeAgentTree(t.Context(), tctx, testMutationTarget(dir), "dir", deleteTreeSummary{}, nil, nil); err == nil {
		t.Fatal("removeAgentTree accepted an uninspected directory removal")
	}
}
