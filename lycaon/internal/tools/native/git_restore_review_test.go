package native

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/git"
	"github.com/lycaon/lycaon/internal/howl/workspace"
	"github.com/lycaon/lycaon/internal/layeredfs/privategit"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/gittest"
	"github.com/lycaon/lycaon/internal/tools"
)

// preparedView binds a worker's calls to the Git folder prepared for them.
func preparedView(t *testing.T, tc tools.ToolContext, project, folder string) tools.GitView {
	t.Helper()
	views, err := privategit.NewManager(privategit.ManagerConfig{BackingDir: filepath.Join(t.TempDir(), "pgit")})
	testutil.FailErr(t, "open private Git", err)
	testutil.FailErr(t, "adopt view", views.AdoptMaterializedView(t.Context(), privategit.MaterializedViewBinding{
		ViewID: "view", WorkerID: tc.Source.WorkerBranchID, RootID: tc.Source.ActiveRootID, TrunkDir: project, WorktreeDir: folder,
	}))
	t.Cleanup(func() { _ = views.ReleaseView("view") })
	view, finish, err := tools.PrepareGitView(t.Context(), tc, views)
	testutil.FailErr(t, "prepare view", err)
	t.Cleanup(func() { testutil.FailErr(t, "finish view", finish()) })
	return view
}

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

	repository := filepath.Join(branch, secondDir)
	gittest.Init(t, repository)
	gittest.Run(t, repository, "config", "user.name", "Test")
	gittest.Run(t, repository, "config", "user.email", "test@example.com")
	target := filepath.Join(repository, "a.go")
	testutil.FailErr(t, "write initial", os.WriteFile(target, []byte("package second\n"), 0o644))
	gittest.Run(t, repository, "add", "--", "a.go")
	gittest.Run(t, repository, "commit", "-m", "initial")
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
				WorkerBranchID:   "worker-1",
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

	mutations := GitMutations{Git: git.NewManager(), Boundary: boundary, View: preparedView(t, makeTC("exact-second", nil), second, repository)}
	if _, err := mutations.Restore(t.Context(), makeTC("only-doubled", func(context.Context, []tools.FileChange) error {
		return nil
	}), git.GitRestoreOpts{Paths: []string{"a.go"}, Worktree: true}); err == nil {
		t.Fatalf("restore succeeded under doubled-only profile %q; expected denial", doubledScope)
	}

	spy := &workerCoordSpy{}
	restoring := func(review func(context.Context, []tools.FileChange) error) tools.ToolContext {
		tc := makeTC("exact-second", review)
		tc.Source.WorkerCoord = spy
		return tc
	}
	// The file moves on during the review, so Git changes nothing.
	dirty, err := os.ReadFile(target)
	testutil.FailErr(t, "read dirty file", err)
	if _, err := mutations.Restore(t.Context(), restoring(func(context.Context, []tools.FileChange) error {
		return os.WriteFile(target, []byte("package second // newer\n"), 0o644)
	}), git.GitRestoreOpts{Paths: []string{"a.go"}, Worktree: true}); err == nil || len(spy.targets) != 1 || len(spy.kept) != 0 {
		t.Fatalf("a restore that changed nothing kept %q of %+v: %v", spy.kept, spy.targets, err)
	}
	testutil.FailErr(t, "write dirty file again", os.WriteFile(target, dirty, 0o644))

	var reviewed []tools.FileChange
	_, err = mutations.Restore(t.Context(), restoring(func(_ context.Context, changes []tools.FileChange) error {
		reviewed = append(reviewed, changes...)
		return nil
	}), git.GitRestoreOpts{Paths: []string{"a.go"}, Worktree: true})
	testutil.FailErr(t, "restore under exact-second profile", err)
	if len(reviewed) != 1 || len(spy.kept) != 1 {
		t.Fatalf("reviewed %d changes and kept %q, want 1 each: %+v", len(reviewed), spy.kept, reviewed)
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
				WorkerBranchID:   "worker-1",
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
	mutations := GitMutations{Git: git.NewManager(), Boundary: boundary, View: preparedView(t, makeTC("all", nil), project, branch)}

	// 1. A link inside the project: review shows the link itself, not its target,
	// and profile scope is checked on the link path.
	testutil.FailErr(t, "remove in-project link", os.Remove(filepath.Join(branch, "in-project-link")))
	testutil.FailErr(t, "repoint in-project link", os.Symlink("other.txt", filepath.Join(branch, "in-project-link")))

	if _, err := mutations.Restore(t.Context(), makeTC("only-target", func(context.Context, []tools.FileChange) error {
		return nil
	}), git.GitRestoreOpts{Paths: []string{"in-project-link"}, Worktree: true}); err == nil {
		t.Fatal("restore of in-project-link succeeded under target-only profile; expected denial")
	}

	var reviewed []tools.FileChange
	restored, err := mutations.Restore(t.Context(), makeTC("only-links", func(_ context.Context, changes []tools.FileChange) error {
		reviewed = append(reviewed, changes...)
		return nil
	}), git.GitRestoreOpts{Paths: []string{"in-project-link"}, Worktree: true})
	testutil.FailErr(t, "restore in-project link", err)
	if len(restored.Paths) != 1 || restored.Paths[0] != "in-project-link" {
		t.Fatalf("restore returned %v, want [in-project-link]", restored)
	}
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
	restored, err = mutations.Restore(t.Context(), makeTC("only-links", func(_ context.Context, changes []tools.FileChange) error {
		reviewed = append(reviewed, changes...)
		return nil
	}), git.GitRestoreOpts{Paths: []string{"dangling-link"}, Worktree: true})
	testutil.FailErr(t, "restore dangling link", err)
	if len(restored.Paths) != 1 || restored.Paths[0] != "dangling-link" {
		t.Fatalf("restore returned %v, want [dangling-link]", restored)
	}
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
	review := gitReview{tc: makeTC("all", func(context.Context, []tools.FileChange) error { return nil }), boundary: boundary, tool: "git_restore"}
	err = review.review(t.Context(), []git.RestoreFile{{
		Path:   "escape-dir/file.txt",
		Before: git.RestoreContent{Exists: true, Bytes: []byte("before\n")},
		After:  git.RestoreContent{Exists: true, Bytes: []byte("after\n")},
	}})
	if err == nil {
		t.Fatal("review succeeded through a symlinked parent leading outside the project; expected refusal")
	}
}

func TestGitRestoreFolderLinkInChatAndWorkerAndCoordinatorScope(t *testing.T) {
	setupRepo := func(t *testing.T) (string, string) {
		t.Helper()
		dir := t.TempDir()
		gittest.Init(t, dir)
		gittest.Run(t, dir, "config", "user.name", "Test")
		gittest.Run(t, dir, "config", "user.email", "test@example.com")
		testutil.FailErr(t, "mkdir realdir", os.MkdirAll(filepath.Join(dir, "realdir"), 0o755))
		testutil.FailErr(t, "write realdir/a.go", os.WriteFile(filepath.Join(dir, "realdir", "a.go"), []byte("package a\n"), 0o600))
		testutil.FailErr(t, "symlink dirlink", os.Symlink("realdir", filepath.Join(dir, "dirlink")))
		gittest.Run(t, dir, "add", "--", "realdir/a.go", "dirlink")
		gittest.Run(t, dir, "commit", "-m", "initial")
		canon := dir
		if resolved, err := filepath.EvalSymlinks(dir); err == nil {
			canon = resolved
		}
		return dir, canon
	}

	boundary := sandbox.NewBoundary(sandbox.Config{ProjectRootRequired: true, RejectSymlinkEscape: true}, []sandbox.ToolProfile{
		{ID: "dirlink-only", Tools: map[string]bool{"git_restore": true}, WriteGlobs: []string{"dirlink/**"}},
		{ID: coordinatorProfileID, Tools: map[string]bool{"git_restore": true}, WriteGlobs: []string{"docs/**"}},
	})

	// 1. Folder link in chat (no worker branch): Abs and ScopeRel both use dirlink/a.go.
	chatDir, canonChat := setupRepo(t)
	chatTC := tools.ToolContext{
		Source: tools.InvocationSource{
			Roots:        []projectroot.RootRef{{ID: "primary", Label: "primary", Path: chatDir, IsPrimary: true}},
			ActiveRootID: "primary",
		},
		Identity: tools.InvocationIdentity{Agent: "dirlink-only"},
	}
	resolvedChat, err := resolveGitReviewTarget(t.Context(), chatTC, boundary, "git_restore", git.RestoreFile{
		Path:   "dirlink/a.go",
		Before: git.RestoreContent{Exists: true, Bytes: []byte("package a\n")},
		After:  git.RestoreContent{Exists: true, Bytes: []byte("package a\n")},
	})
	testutil.FailErr(t, "chat folder link resolve", err)
	wantChatAbs := filepath.Join(canonChat, "dirlink", "a.go")
	if resolvedChat.Abs != wantChatAbs || resolvedChat.ScopeRel != "dirlink/a.go" {
		t.Fatalf("chat folder link resolved = (Abs=%q, ScopeRel=%q), want (%q, dirlink/a.go)", resolvedChat.Abs, resolvedChat.ScopeRel, wantChatAbs)
	}

	// 2. Folder link in worker folder: Abs and ScopeRel both use dirlink/a.go, not realdir/a.go.
	projectDir := t.TempDir()
	workerBranch, canonBranch := setupRepo(t)
	workerTC := tools.ToolContext{
		Source: tools.InvocationSource{
			Roots:            []projectroot.RootRef{{ID: "primary", Label: "primary", Path: projectDir, IsPrimary: true}},
			ActiveRootID:     "primary",
			WorkerBranchRoot: workerBranch,
			BranchWorkspace:  testutil.CompleteBranchWorkspace{},
		},
		Identity: tools.InvocationIdentity{WorkerJobID: "worker-1", Agent: "dirlink-only"},
	}
	resolvedWorker, err := resolveGitReviewTarget(t.Context(), workerTC, boundary, "git_restore", git.RestoreFile{
		Path:   "dirlink/a.go",
		Before: git.RestoreContent{Exists: true, Bytes: []byte("package a\n")},
		After:  git.RestoreContent{Exists: true, Bytes: []byte("package a\n")},
	})
	testutil.FailErr(t, "worker folder link resolve", err)
	wantWorkerAbs := filepath.Join(canonBranch, "dirlink", "a.go")
	if resolvedWorker.Abs != wantWorkerAbs || resolvedWorker.ScopeRel != "dirlink/a.go" {
		t.Fatalf("worker folder link resolved = (Abs=%q, ScopeRel=%q), want (%q, dirlink/a.go)", resolvedWorker.Abs, resolvedWorker.ScopeRel, wantWorkerAbs)
	}

	// 3. Coordinator profile with a path outside its write-glob list is refused.
	coordTC := tools.ToolContext{
		Source: tools.InvocationSource{
			Roots:        []projectroot.RootRef{{ID: "primary", Label: "primary", Path: chatDir, IsPrimary: true}},
			ActiveRootID: "primary",
		},
		Identity: tools.InvocationIdentity{Agent: coordinatorProfileID},
	}
	mutations := GitMutations{Git: git.NewManager(), Boundary: boundary}
	target := filepath.Join(chatDir, "realdir", "a.go")
	testutil.FailErr(t, "edit realdir/a.go", os.WriteFile(target, []byte("edited\n"), 0o600))
	for _, path := range []string{"realdir/a.go", "realdir", "."} {
		if _, err := mutations.Restore(t.Context(), coordTC, git.GitRestoreOpts{Paths: []string{path}, Worktree: true}); err == nil {
			t.Fatalf("coordinator restore of %q succeeded outside its write-glob list; expected refusal", path)
		}
		if raw, err := os.ReadFile(target); err != nil || string(raw) != "edited\n" {
			t.Fatalf("refused restore of %q changed the file to %q (%v)", path, raw, err)
		}
	}
}

// A tracked folder can be replaced by a link to .git after the index was
// written. Restoring it replaces the link and leaves the metadata alone.
func TestGitRestoreThroughLinkLeavesRepositoryMetadata(t *testing.T) {
	dir := t.TempDir()
	gittest.Init(t, dir)
	gittest.Run(t, dir, "config", "user.name", "Test")
	gittest.Run(t, dir, "config", "user.email", "test@example.com")
	folder := filepath.Join(dir, "docs")
	testutil.FailErr(t, "create folder", os.Mkdir(folder, 0o755))
	for _, name := range []string{"config", "info/exclude", "HEAD"} {
		testutil.FailErr(t, "create parent of "+name, os.MkdirAll(filepath.Dir(filepath.Join(folder, name)), 0o755))
		testutil.FailErr(t, "write "+name, os.WriteFile(filepath.Join(folder, name), []byte("tracked\n"), 0o600))
		gittest.Run(t, dir, "add", "--", "docs/"+name)
		gittest.Run(t, dir, "commit", "-m", name)
	}
	metadata := map[string]string{}
	testutil.FailErr(t, "create metadata folder", os.MkdirAll(filepath.Join(dir, ".git", "info"), 0o755))
	testutil.FailErr(t, "write metadata", os.WriteFile(filepath.Join(dir, ".git", "info", "exclude"), []byte("local\n"), 0o600))
	for _, name := range []string{"config", "info/exclude", "HEAD"} {
		raw, err := os.ReadFile(filepath.Join(dir, ".git", name))
		testutil.FailErr(t, "read metadata", err)
		metadata[name] = string(raw)
	}
	testutil.FailErr(t, "remove folder", os.RemoveAll(folder))
	testutil.FailErr(t, "link folder to metadata", os.Symlink(".git", folder))

	boundary := sandbox.NewBoundary(sandbox.Config{ProjectRootRequired: true, RejectSymlinkEscape: true}, []sandbox.ToolProfile{
		{ID: "all", Tools: map[string]bool{"git_restore": true}, WriteGlobs: []string{"**"}},
	})
	tc := tools.ToolContext{
		Source: tools.InvocationSource{
			Roots:        []projectroot.RootRef{{ID: "primary", Label: "primary", Path: dir, IsPrimary: true}},
			ActiveRootID: "primary",
		},
		Identity: tools.InvocationIdentity{Agent: "all"},
		Files:    tools.InvocationFiles{FileChangeReview: func(context.Context, []tools.FileChange) error { return nil }},
	}
	// The commit before the last lacks docs/HEAD: two files are written, one removed.
	_, restoreErr := GitMutations{Git: git.NewManager(), Boundary: boundary}.Restore(t.Context(), tc,
		git.GitRestoreOpts{Paths: []string{"docs"}, Source: "HEAD~1", Worktree: true})
	for name, want := range metadata {
		got, err := os.ReadFile(filepath.Join(dir, ".git", name))
		if err != nil || string(got) != want {
			t.Errorf(".git/%s changed: %q, %v", name, got, err)
		}
	}
	testutil.FailErr(t, "restore linked folder", restoreErr)
	info, err := os.Lstat(folder)
	testutil.FailErr(t, "stat restored folder", err)
	for _, name := range []string{"config", "info/exclude"} {
		restored, err := os.ReadFile(filepath.Join(folder, name))
		if err != nil || !info.IsDir() || string(restored) != "tracked\n" {
			t.Fatalf("docs is %s, docs/%s %q, %v", info.Mode(), name, restored, err)
		}
	}
}

type restoreInventory struct{ scope workspace.Scope }

func (r restoreInventory) WithInventory(_ context.Context, fn func(workspace.Inventory) error) error {
	return fn(workspace.Inventory{Scope: r.scope})
}

type restoredEntry struct{ root, path string }

type restoreRecorder struct{ entries []restoredEntry }

func (r *restoreRecorder) RecordPrimaryMutation(_ context.Context, _, root, path string) {
	r.entries = append(r.entries, restoredEntry{root, path})
}

// The checked, reviewed and recorded place is the entry in the call's own
// folder, also when another attached folder lies inside it or the entry is a
// link that leads away.
func TestGitRestoreNamesTheEntryInTheFolderItRestores(t *testing.T) {
	app, outside := t.TempDir(), t.TempDir()
	lib, leaf := filepath.Join(app, "lib"), filepath.Join(app, "leaf")
	gittest.Init(t, app)
	gittest.Run(t, app, "config", "user.name", "Test")
	gittest.Run(t, app, "config", "user.email", "test@example.com")
	testutil.FailErr(t, "create folder", os.Mkdir(lib, 0o755))
	testutil.FailErr(t, "write tracked file", os.WriteFile(filepath.Join(lib, "note"), []byte("tracked\n"), 0o600))
	testutil.FailErr(t, "create tracked link", os.Symlink("lib/note", leaf))
	gittest.Run(t, app, "add", "--", "lib/note", "leaf")
	gittest.Run(t, app, "commit", "-m", "initial")
	secret := filepath.Join(outside, "secret")
	testutil.FailErr(t, "write linked file", os.WriteFile(secret, []byte("theirs\n"), 0o600))
	testutil.FailErr(t, "change tracked file", os.WriteFile(filepath.Join(lib, "note"), []byte("changed\n"), 0o600))
	testutil.FailErr(t, "remove link", os.Remove(leaf))
	testutil.FailErr(t, "repoint link", os.Symlink(secret, leaf))

	private := filepath.Join(t.TempDir(), "private")
	testutil.FailErr(t, "create private folder", os.Mkdir(private, 0o700))
	databases := workspace.NewDirectory(private, nil)
	t.Cleanup(func() { testutil.FailErr(t, "close databases", databases.Close()) })
	scope := workspace.Scope{Project: "p", Session: "s", Actor: "agent"}
	frame, err := databases.Capture(t.Context(), restoreInventory{scope}, scope)
	testutil.FailErr(t, "capture databases", err)
	boundary := sandbox.NewBoundary(sandbox.Config{ProjectRootRequired: true, RejectSymlinkEscape: true}, []sandbox.ToolProfile{
		{ID: "restorer", Tools: map[string]bool{"git_restore": true}, WriteGlobs: []string{"lib/**", "leaf"}},
	})

	for _, path := range []string{"lib/note", "leaf"} {
		recorder := &restoreRecorder{}
		var reviewed []restoredEntry
		call := tools.ToolContext{
			Source: tools.InvocationSource{
				Roots:            []projectroot.RootRef{{ID: "app", Label: "app", Path: app, IsPrimary: true}, {ID: "lib", Label: "lib", Path: lib}},
				ActiveRootID:     "app",
				MutationRecorder: recorder,
			},
			Identity: tools.InvocationIdentity{SessionID: "s", Agent: "restorer"},
			Host:     tools.InvocationHost{Databases: frame},
			Files: tools.InvocationFiles{FileChangeReview: func(_ context.Context, changes []tools.FileChange) error {
				for _, change := range changes {
					reviewed = append(reviewed, restoredEntry{change.Preview.RootID, change.Preview.Path})
				}
				return nil
			}},
		}
		resolved, err := resolveGitReviewTarget(t.Context(), call, boundary, "git_restore", git.RestoreFile{Path: path})
		if err != nil {
			t.Errorf("%s: %v", path, err)
			continue
		}
		if at := resolved.EffectLocation(); at.Root != app || filepath.ToSlash(at.Rel) != path || resolved.Root.ID != "app" || resolved.DisplayPath != path {
			t.Errorf("%s names %+v, shown as %q in %q", path, at, resolved.DisplayPath, resolved.Root.ID)
		}
		_, err = GitMutations{Git: git.NewManager(), Boundary: boundary}.Restore(t.Context(), call, git.GitRestoreOpts{Paths: []string{path}, Worktree: true})
		testutil.FailErr(t, "restore "+path, err)
		want := restoredEntry{"app", path}
		if !slices.Equal(reviewed, []restoredEntry{want}) || slices.ContainsFunc(recorder.entries, func(e restoredEntry) bool { return e != want }) {
			t.Errorf("%s: reviewed %v, recorded %v, want %v", path, reviewed, recorder.entries, want)
		}
	}
	if got, err := os.ReadFile(leaf); err != nil || string(got) != "tracked\n" {
		t.Errorf("the restored link reads %q: %v", got, err)
	}
	if got, err := os.ReadFile(secret); err != nil || string(got) != "theirs\n" {
		t.Errorf("restore changed the file its link named: %q, %v", got, err)
	}
}
