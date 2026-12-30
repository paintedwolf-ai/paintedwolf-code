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

func TestGitRestoreReviewSymlinksAndEscapingParent(t *testing.T) {
	base := t.TempDir()
	project := filepath.Join(base, "project")
	branch := filepath.Join(base, "branch")
	outside := t.TempDir()
	for _, dir := range []string{project, branch} {
		testutil.FailErr(t, "mkdir "+dir, os.MkdirAll(dir, 0o755))
	}

	gittest.Init(t, branch)
	gittest.Run(t, branch, "config", "user.name", "Test")
	gittest.Run(t, branch, "config", "user.email", "test@example.com")

	testutil.FailErr(t, "write target", os.WriteFile(filepath.Join(branch, "target.txt"), []byte("target\n"), 0o644))
	testutil.FailErr(t, "write other", os.WriteFile(filepath.Join(branch, "other.txt"), []byte("other\n"), 0o644))
	testutil.FailErr(t, "create in-project link", os.Symlink("target.txt", filepath.Join(branch, "in-project-link")))
	testutil.FailErr(t, "create dangling link", os.Symlink("missing-initial.txt", filepath.Join(branch, "dangling-link")))
	gittest.Run(t, branch, "add", "--", "target.txt", "other.txt", "in-project-link", "dangling-link")
	gittest.Run(t, branch, "commit", "-m", "initial")

	canonBranch := branch
	if resolved, err := filepath.EvalSymlinks(branch); err == nil {
		canonBranch = resolved
	}

	roots := []projectroot.RootRef{{ID: "primary", Label: "primary", Path: project, IsPrimary: true}}
	makeTC := func(profile string, review func(context.Context, []tools.FileChange) error) tools.ToolContext {
		return tools.ToolContext{
			Source: tools.InvocationSource{
				Roots:            roots,
				ActiveRootID:     "primary",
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

	boundary := sandbox.NewBoundary(sandbox.Config{ProjectRootRequired: true, RejectSymlinkEscape: true}, []sandbox.ToolProfile{
		{ID: "only-links", Tools: map[string]bool{"git_restore": true}, WriteGlobs: []string{"in-project-link", "dangling-link"}},
		{ID: "only-target", Tools: map[string]bool{"git_restore": true}, WriteGlobs: []string{"target.txt", "other.txt"}},
		{ID: "all", Tools: map[string]bool{"git_restore": true}, WriteGlobs: []string{"**"}},
	})
	mutations := GitMutations{Git: git.NewManager(), Boundary: boundary}

	// 1. A link inside the project: review shows the link itself, not its target,
	// and profile scope is checked on the link path.
	testutil.FailErr(t, "remove in-project link", os.Remove(filepath.Join(branch, "in-project-link")))
	testutil.FailErr(t, "repoint in-project link", os.Symlink("other.txt", filepath.Join(branch, "in-project-link")))

	if _, err := mutations.Restore(t.Context(), makeTC("only-target", func(context.Context, []tools.FileChange) error {
		return nil
	}), git.GitRestoreOpts{Paths: []string{"."}, Worktree: true}); err == nil {
		t.Fatal("restore of in-project-link succeeded under target-only profile; expected denial")
	}

	var reviewed []tools.FileChange
	_, err := mutations.Restore(t.Context(), makeTC("only-links", func(_ context.Context, changes []tools.FileChange) error {
		reviewed = append(reviewed, changes...)
		return nil
	}), git.GitRestoreOpts{Paths: []string{"."}, Worktree: true})
	testutil.FailErr(t, "restore in-project link", err)
	wantInProjectLink := filepath.Join(canonBranch, "in-project-link")
	if len(reviewed) != 1 || reviewed[0].Path != wantInProjectLink || reviewed[0].Preview.Path != wantInProjectLink {
		t.Fatalf("in-project link review = %+v, want single change at %q", reviewed, wantInProjectLink)
	}
	gotTarget, err := os.Readlink(filepath.Join(branch, "in-project-link"))
	testutil.FailErr(t, "read restored in-project link", err)
	if gotTarget != "target.txt" {
		t.Fatalf("restored in-project link target = %q, want %q", gotTarget, "target.txt")
	}

	// 2. A link with a missing target is admitted and reviewed at the link path.
	testutil.FailErr(t, "remove dangling link", os.Remove(filepath.Join(branch, "dangling-link")))
	testutil.FailErr(t, "repoint dangling link", os.Symlink("missing-updated.txt", filepath.Join(branch, "dangling-link")))

	reviewed = nil
	_, err = mutations.Restore(t.Context(), makeTC("only-links", func(_ context.Context, changes []tools.FileChange) error {
		reviewed = append(reviewed, changes...)
		return nil
	}), git.GitRestoreOpts{Paths: []string{"."}, Worktree: true})
	testutil.FailErr(t, "restore dangling link", err)
	wantDanglingLink := filepath.Join(canonBranch, "dangling-link")
	if len(reviewed) != 1 || reviewed[0].Path != wantDanglingLink || reviewed[0].Preview.Path != wantDanglingLink {
		t.Fatalf("dangling link review = %+v, want single change at %q", reviewed, wantDanglingLink)
	}
	gotTarget, err = os.Readlink(filepath.Join(branch, "dangling-link"))
	testutil.FailErr(t, "read restored dangling link", err)
	if gotTarget != "missing-initial.txt" {
		t.Fatalf("restored dangling link target = %q, want %q", gotTarget, "missing-initial.txt")
	}

	// 3. A linked parent folder that leads outside the project is still refused.
	testutil.FailErr(t, "create escaping parent link", os.Symlink(outside, filepath.Join(branch, "escape-dir")))
	err = reviewGitFiles(t.Context(), makeTC("all", func(context.Context, []tools.FileChange) error {
		return nil
	}), boundary, "git_restore", []git.RestoreFile{{
		Path:   "escape-dir/file.txt",
		Before: git.RestoreContent{Exists: true, Bytes: []byte("before\n")},
		After:  git.RestoreContent{Exists: true, Bytes: []byte("after\n")},
	}})
	if err == nil {
		t.Fatal("reviewGitFiles succeeded through a symlinked parent leading outside the project; expected refusal")
	}
}
