package adapter

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/layeredfs/privategit"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/gittest"
)

func TestCopiedMetadataReportsEveryFailedRead(t *testing.T) {
	dir := t.TempDir()
	testutil.FailErr(t, "seed", os.WriteFile(filepath.Join(dir, "file"), []byte("base"), 0o644))
	gittest.InitCommit(t, dir, "base")
	gittest.Run(t, dir, "pack-refs", "--all")
	gittest.Run(t, dir, "update-ref", "--create-reflog", "refs/stash", "HEAD")
	gittest.Run(t, dir, "update-index", "--split-index")
	source := filepath.Join(dir, ".git")
	info := filepath.Join(source, "info")
	testutil.FailErr(t, "create info", os.MkdirAll(info, 0o755))
	testutil.FailErr(t, "exclude private files", os.WriteFile(filepath.Join(info, "exclude"), []byte("private\n"), 0o644))

	held := surveyedGitSource(t, source)
	stage := t.TempDir()
	_, err := held.populate(t.Context(), stage)
	testutil.FailErr(t, "seed private repository", err)
	// Deny each real input that supplied a file in the successful copy, and
	// require the full expected set so a file dropped from copy cannot vanish
	// from the test silently.
	tested := make(map[string]bool)
	hasSharedIndex := false
	err = filepath.WalkDir(stage, func(path string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		rel, err := filepath.Rel(stage, path)
		if err != nil {
			return err
		}
		slashRel := filepath.ToSlash(rel)
		tested[slashRel] = true
		if strings.HasPrefix(slashRel, "sharedindex.") {
			hasSharedIndex = true
		}
		t.Run(rel, func(t *testing.T) {
			checkDeniedMetadata(t, held, source, rel)
		})
		return nil
	})
	testutil.FailErr(t, "walk seeded metadata", err)
	for _, required := range []string{"HEAD", "config", "packed-refs", "index", "info/exclude", "logs/HEAD", "logs/refs/stash"} {
		if !tested[required] {
			t.Errorf("required copied metadata %q was not copied or tested (tested=%v)", required, tested)
		}
	}
	if !hasSharedIndex {
		t.Errorf("expected split-index sharedindex.* file to be copied and tested (tested=%v)", tested)
	}
	t.Run("unlistable log folder", func(t *testing.T) {
		checkDeniedMetadata(t, held, source, filepath.Join("logs", "refs"))
	})
}

func checkDeniedMetadata(t *testing.T, held *seedGitSource, source, rel string) {
	t.Helper()
	input := filepath.Join(source, rel)
	stat, err := os.Stat(input)
	testutil.FailErr(t, "stat original", err)
	testutil.FailErr(t, "deny read", os.Chmod(input, 0))
	t.Cleanup(func() { testutil.FailErr(t, "restore mode", os.Chmod(input, stat.Mode().Perm())) })
	if f, err := os.Open(input); err == nil {
		_ = f.Close()
		// Privileged users can read mode 000. A link loop denies them too.
		saved := filepath.Join(t.TempDir(), "original")
		testutil.FailErr(t, "hold original", os.Rename(input, saved))
		t.Cleanup(func() {
			testutil.FailErr(t, "remove link", os.Remove(input))
			testutil.FailErr(t, "restore original", os.Rename(saved, input))
		})
		testutil.FailErr(t, "make link loop", os.Symlink(filepath.Base(input), input))
	} else if !errors.Is(err, fs.ErrPermission) {
		t.Fatalf("deny read of %s: %v", rel, err)
	}
	_, err = held.populate(t.Context(), t.TempDir())
	var failed *fs.PathError
	if !errors.As(err, &failed) || (failed.Path != rel && failed.Path != input) {
		t.Fatalf("copy without %q returned %v", rel, err)
	}
}

func surveyedGitSource(t *testing.T, source string) *seedGitSource {
	t.Helper()
	held, err := resolveAndValidateGitSpec(SeedGitRepoSpec{SourceGitPath: source})
	testutil.FailErr(t, "open source", err)
	t.Cleanup(held.close)
	_, _, err = held.survey(t.Context(), 0, 0)
	testutil.FailErr(t, "survey open repository", err)
	return held
}

func TestCopyUsesTheSurveyedFolderAndAllowsExpiredLogs(t *testing.T) {
	dir := t.TempDir()
	source := filepath.Join(dir, ".git")
	original := "ref: refs/heads/original"
	testutil.FailErr(t, "create log folder", os.MkdirAll(filepath.Join(source, "logs"), 0o700))
	testutil.FailErr(t, "write HEAD", os.WriteFile(filepath.Join(source, "HEAD"), []byte(original+"\n"), 0o600))
	log := filepath.Join(source, "logs", "HEAD")
	testutil.FailErr(t, "write log", os.WriteFile(log, []byte("entry"), 0o600))
	held := surveyedGitSource(t, source)
	testutil.FailErr(t, "expire log", os.Remove(log))
	testutil.FailErr(t, "move original", os.Rename(source, filepath.Join(dir, "original")))
	testutil.FailErr(t, "create replacement", os.Mkdir(source, 0o700))
	testutil.FailErr(t, "change HEAD", os.WriteFile(filepath.Join(source, "HEAD"), []byte("ref: refs/heads/new\n"), 0o600))
	stage := t.TempDir()
	head, err := held.populate(t.Context(), stage)
	testutil.FailErr(t, "copy from held root", err)
	if head != original {
		t.Fatalf("copied replacement HEAD %q", head)
	}
	if _, err := os.Stat(filepath.Join(stage, "logs", "HEAD")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("expired log in new copy: %v", err)
	}
}

func TestLinkedRepositoryMustOwnTheOpenWorktreeFolder(t *testing.T) {
	base, err := filepath.EvalSymlinks(t.TempDir())
	testutil.FailErr(t, "resolve fixture", err)
	testutil.FailErr(t, "seed", os.WriteFile(filepath.Join(base, "file"), []byte("base"), 0o644))
	gittest.InitCommit(t, base, "base")
	tree := filepath.Join(base, "linked")
	gittest.Run(t, base, "worktree", "add", "-b", "linked", tree)
	admin := filepath.Join(base, ".git", "worktrees", "linked")
	git, err := privategit.OpenProjectGitFolder(admin)
	testutil.FailErr(t, "open worktree", err)
	held := &seedGitSource{git: git, common: git}
	defer held.close()

	// Both folders carry valid markers. Only one still belongs to the repository.
	moved := filepath.Join(base, "old")
	testutil.FailErr(t, "move worktree metadata", os.Rename(admin, moved))
	testutil.FailErr(t, "replace worktree metadata", os.CopyFS(admin, os.DirFS(moved)))
	spec := SeedGitRepoSpec{SourceGitPath: filepath.Join(tree, ".git"), IsGitlink: true}
	err = held.authorize(spec, []string{tree})
	var refused *AdapterError
	if !errors.As(err, &refused) || refused.ReasonCode != ReasonUnauthorizedRoot || errors.Is(err, errExternalGitlink) {
		t.Fatalf("worktree no longer in this repository returned %v", err)
	}
}

func TestCopyResolvesOnlyExistingGrantsThroughAliases(t *testing.T) {
	base := t.TempDir()
	parent := filepath.Join(base, "projects")
	repo := filepath.Join(parent, "project")
	testutil.FailErr(t, "make project", os.MkdirAll(repo, 0o700))
	testutil.FailErr(t, "seed project", os.WriteFile(filepath.Join(repo, "file"), []byte("base"), 0o600))
	gittest.InitCommit(t, repo, "base")
	linked := filepath.Join(parent, "linked")
	gittest.Run(t, repo, "worktree", "add", "-b", "linked", linked)
	alias := filepath.Join(base, "alias")
	testutil.FailErr(t, "name the same folders through a link", os.Symlink(parent, alias))
	for _, name := range []string{"project", "linked"} {
		t.Run(name, func(t *testing.T) {
			folder := filepath.Join(alias, name)
			spec := SeedGitRepoSpec{SourceGitPath: filepath.Join(folder, ".git"), AuthorizedGitDirs: []string{folder}}
			if name == "linked" {
				link, err := os.ReadFile(spec.SourceGitPath)
				testutil.FailErr(t, "read worktree link", err)
				spec.IsGitlink, spec.GitlinkContent = true, string(link)
			}
			source, err := resolveAndValidateGitSpec(spec)
			testutil.FailErr(t, "open through an alias", err)
			defer source.close()
			_, _, err = source.survey(t.Context(), 0, 0)
			testutil.FailErr(t, "survey through an alias", err)
			head, err := source.populate(t.Context(), t.TempDir())
			testutil.FailErr(t, "copy through an alias", err)
			if head != "ref: "+strings.TrimSpace(gittest.Run(t, folder, "symbolic-ref", "HEAD")) {
				t.Fatalf("wrong copied head %q", head)
			}

			// An unrelated missing grant is skipped and does not stop the copy.
			spec.AuthorizedGitDirs = append(spec.AuthorizedGitDirs, filepath.Join(alias, "missing"))
			withMissing, err := resolveAndValidateGitSpec(spec)
			testutil.FailErr(t, "copy with unrelated missing grant", err)
			withMissing.close()

			// A repository that would need the missing grant stays refused.
			if name == "project" {
				needMissing := spec
				needMissing.AuthorizedGitDirs = []string{filepath.Join(alias, "missing")}
				extra, err := resolveAndValidateGitSpec(needMissing)
				if err == nil {
					extra.close()
				}
				var refused *AdapterError
				if !errors.As(err, &refused) || refused.ReasonCode != ReasonUnauthorizedRoot {
					t.Fatalf("repository needing missing grant returned %v, want ReasonUnauthorizedRoot", err)
				}
			}
		})
	}
}

func TestCopyAndLinkedWorktreeTraverseSearchOnlyParent(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root ignores 0111 directory permissions")
	}
	base := t.TempDir()
	parent := filepath.Join(base, "search-only")
	repo := filepath.Join(parent, "project")
	testutil.FailErr(t, "make project", os.MkdirAll(repo, 0o700))
	testutil.FailErr(t, "seed project", os.WriteFile(filepath.Join(repo, "file"), []byte("base"), 0o600))
	gittest.InitCommit(t, repo, "base")
	linked := filepath.Join(parent, "linked")
	gittest.Run(t, repo, "worktree", "add", "-b", "linked", linked)

	testutil.FailErr(t, "chmod search-only parent", os.Chmod(parent, 0o111))
	t.Cleanup(func() { _ = os.Chmod(parent, 0o700) })

	if _, err := os.ReadDir(parent); err == nil {
		t.Fatal("listing 0111 parent succeeded unexpectedly")
	}
	child, err := os.Open(filepath.Join(repo, "file"))
	testutil.FailErr(t, "open child below 0111 parent", err)
	testutil.FailErr(t, "close child", child.Close())

	for _, name := range []string{"project", "linked"} {
		t.Run(name, func(t *testing.T) {
			folder := filepath.Join(parent, name)
			spec := SeedGitRepoSpec{SourceGitPath: filepath.Join(folder, ".git"), AuthorizedGitDirs: []string{folder}}
			if name == "linked" {
				link, err := os.ReadFile(spec.SourceGitPath)
				testutil.FailErr(t, "read worktree link", err)
				spec.IsGitlink, spec.GitlinkContent = true, string(link)
			}
			source, err := resolveAndValidateGitSpec(spec)
			testutil.FailErr(t, "open below 0111 parent", err)
			defer source.close()
			_, _, err = source.survey(t.Context(), 0, 0)
			testutil.FailErr(t, "survey below 0111 parent", err)
			head, err := source.populate(t.Context(), t.TempDir())
			testutil.FailErr(t, "copy below 0111 parent", err)
			if head != "ref: "+strings.TrimSpace(gittest.Run(t, folder, "symbolic-ref", "HEAD")) {
				t.Fatalf("wrong copied head %q", head)
			}
		})
	}
	linkedDotGit := filepath.Join(linked, ".git")
	linkedRaw, err := os.ReadFile(linkedDotGit)
	testutil.FailErr(t, "read linked worktree link", err)
	linkedGitDir, err := privategit.ParseGitdirPointer(linked, string(linkedRaw))
	testutil.FailErr(t, "parse linked gitdir", err)
	if _, err := privategit.ProveLinkedWorktree(linkedDotGit, linkedGitDir); err != nil {
		t.Fatalf("ProveLinkedWorktree below 0111 parent: %v", err)
	}
}
