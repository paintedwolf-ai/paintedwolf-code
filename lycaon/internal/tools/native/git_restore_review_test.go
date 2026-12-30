package native

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/git"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/gittest"
	"github.com/lycaon/lycaon/internal/tools"
)

func TestGitRestoreReviewMultiRootWorkerSecondFolder(t *testing.T) {
	base := t.TempDir()
	first := filepath.Join(base, "first")
	second := filepath.Join(base, "second")
	branch := filepath.Join(base, "branch")
	firstDir, err := projectroot.BranchDirForID("first")
	testutil.FailErr(t, "first branch dir", err)
	secondDir, err := projectroot.BranchDirForID("second")
	testutil.FailErr(t, "second branch dir", err)
	for _, dir := range []string{first, second, filepath.Join(branch, firstDir), filepath.Join(branch, secondDir)} {
		testutil.FailErr(t, "mkdir "+dir, os.MkdirAll(dir, 0o755))
	}

	gittest.Init(t, branch)
	gittest.Run(t, branch, "config", "user.name", "Test")
	gittest.Run(t, branch, "config", "user.email", "test@example.com")
	target := filepath.Join(branch, secondDir, "a.go")
	testutil.FailErr(t, "write initial", os.WriteFile(target, []byte("package second\n"), 0o644))
	gittest.Run(t, branch, "add", "--", filepath.ToSlash(filepath.Join(secondDir, "a.go")))
	gittest.Run(t, branch, "commit", "-m", "initial")
	testutil.FailErr(t, "dirty file", os.WriteFile(target, []byte("package second // dirty\n"), 0o644))

	wantScopeRel := filepath.ToSlash(filepath.Join(secondDir, "a.go"))
	wantAbs := target
	if canon, err := filepath.EvalSymlinks(target); err == nil {
		wantAbs = canon
	}

	roots := []projectroot.RootRef{
		{ID: "first", Label: "first", Path: first, IsPrimary: true},
		{ID: "second", Label: "second", Path: second, IsPrimary: false},
	}
	makeTC := func(profile string, review func(context.Context, []tools.FileChange) error) tools.ToolContext {
		return tools.ToolContext{
			Source: tools.InvocationSource{
				Roots:            roots,
				ActiveRootID:     "second",
				WorkerBranchRoot: branch,
				BranchWorkspace:  testutil.CompleteBranchWorkspace{},
			},
			Identity: tools.InvocationIdentity{
				WorkerJobID: "worker-1",
				Agent:       profile,
			},
			Files: tools.InvocationFiles{
				FileChangeReview: review,
			},
		}
	}

	// A profile allowing only the doubled path must deny: the checked path must be root-second/a.go.
	doubledScope := filepath.ToSlash(filepath.Join(secondDir, secondDir, "a.go"))
	boundary := sandbox.NewBoundary(sandbox.Config{ProjectRootRequired: true, RejectSymlinkEscape: true}, []sandbox.ToolProfile{
		{ID: "exact-second", Tools: map[string]bool{"git_restore": true}, WriteGlobs: []string{wantScopeRel}},
		{ID: "only-doubled", Tools: map[string]bool{"git_restore": true}, WriteGlobs: []string{doubledScope}},
	})

	mutations := GitMutations{Git: git.NewManager(), Boundary: boundary}
	if _, err := mutations.Restore(t.Context(), makeTC("only-doubled", func(context.Context, []tools.FileChange) error {
		return nil
	}), git.GitRestoreOpts{Paths: []string{"a.go"}, Worktree: true}); err == nil {
		t.Fatalf("restore succeeded under doubled-only profile %q; expected denial", doubledScope)
	}

	var reviewed []tools.FileChange
	_, err = mutations.Restore(t.Context(), makeTC("exact-second", func(_ context.Context, changes []tools.FileChange) error {
		reviewed = append(reviewed, changes...)
		return nil
	}), git.GitRestoreOpts{Paths: []string{"a.go"}, Worktree: true})
	testutil.FailErr(t, "restore under exact-second profile", err)
	if len(reviewed) != 1 {
		t.Fatalf("reviewed %d changes, want 1: %+v", len(reviewed), reviewed)
	}
	if reviewed[0].Path != wantAbs || reviewed[0].Preview.Path != wantAbs {
		t.Fatalf("approval path = (%q, preview %q), want %q", reviewed[0].Path, reviewed[0].Preview.Path, wantAbs)
	}
	if reviewed[0].Preview.Before != "package second // dirty\n" || reviewed[0].Preview.After != "package second\n" {
		t.Fatalf("unexpected preview diff: before=%q after=%q", reviewed[0].Preview.Before, reviewed[0].Preview.After)
	}
	gotBody, err := os.ReadFile(target)
	testutil.FailErr(t, "read restored file", err)
	if string(gotBody) != "package second\n" {
		t.Fatalf("restored body = %q, want %q", string(gotBody), "package second\n")
	}
}
