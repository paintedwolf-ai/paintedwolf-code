package gitcmd

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"syscall"

	"github.com/lycaon/lycaon/internal/git"
	"github.com/lycaon/lycaon/internal/gitexec"
	"github.com/lycaon/lycaon/internal/gitrepo"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
)

func resolveCommandDir(ctx context.Context, p Prepared, stderr io.Writer, write bool) (string, int, error) {
	dir := p.paths.Cwd().Abs
	for _, field := range p.command.dirs {
		next := field.Value
		if filepath.IsAbs(next) {
			dir = next
		} else {
			dir = filepath.Join(dir, next)
		}
		bound, err := p.paths.Bind(ctx, dir, write && filepath.Clean(dir) != filepath.Clean(p.paths.Cwd().Abs))
		if err != nil {
			return "", 0, err
		}
		if info, err := os.Stat(bound.Resolved.Abs); err != nil || !info.IsDir() {
			reason := projectpaths.UtilityMessage(syscall.ENOENT)
			if err == nil {
				reason = projectpaths.UtilityMessage(syscall.ENOTDIR)
			}
			_, _ = fmt.Fprintf(stderr, "fatal: cannot change to '%s': %s\n", next, reason)
			return "", 128, nil
		}
		dir = bound.Resolved.Abs
	}
	return dir, 0, nil
}

// commandDir is the directory the command's -C options name, unbound; the
// command binds it before it runs anything there.
func (p Prepared) commandDir() string {
	var dir string
	if p.paths != nil {
		dir = p.paths.Cwd().Abs
	}
	for _, field := range p.command.dirs {
		next := field.Value
		if filepath.IsAbs(next) {
			dir = next
		} else {
			dir = filepath.Join(dir, next)
		}
	}
	return dir
}

// resolveCommandRepo finds the repository a command acts on. A read that finds
// none on a worker branch, a copy without Git metadata, states that for the
// program's warning; Git's own fatal and status stand.
func resolveCommandRepo(ctx context.Context, p Prepared, tc tools.ToolContext, stderr io.Writer, write bool) (string, gitrepo.Repo, int, error) {
	dir, status, err := resolveCommandDir(ctx, p, stderr, false)
	if err != nil || status != 0 {
		return "", gitrepo.Repo{}, status, err
	}
	repo, err := gitrepo.Discover(dir)
	if err != nil && !errors.Is(err, gitrepo.ErrNotRepository) {
		return "", gitrepo.Repo{}, 0, err
	}
	if err != nil {
		if !write && tc.Effects.GitNoRepository != nil && strings.TrimSpace(tc.Source.WorkerBranchRoot) != "" {
			tc.Effects.GitNoRepository.Store(true)
		}
		_, _ = io.WriteString(stderr, "fatal: not a git repository (or any of the parent directories): .git\n")
		return "", gitrepo.Repo{}, 128, nil
	}
	boundRepo, err := p.paths.Bind(ctx, repo.Root, false)
	if err != nil {
		return "", gitrepo.Repo{}, 0, err
	}
	repo.Root = boundRepo.Resolved.Abs
	return dir, repo, 0, nil
}

func repoRelPaths(ctx context.Context, p Prepared, dir, repoRoot string, rawPaths []string) ([]string, error) {
	if len(rawPaths) == 0 {
		return nil, nil
	}
	out := make([]string, 0, len(rawPaths))
	cleanRepo := filepath.Clean(repoRoot)
	for _, raw := range rawPaths {
		target := raw
		if !filepath.IsAbs(target) {
			target = filepath.Join(dir, target)
		}
		if filepath.Clean(target) == cleanRepo {
			out = append(out, ".")
			continue
		}
		bound, err := p.paths.Bind(ctx, target, p.writes)
		if err != nil {
			return nil, err
		}
		rel, err := filepath.Rel(cleanRepo, bound.Resolved.Abs)
		if err != nil || sandbox.HasParentTraversal(rel) {
			return nil, &toolrejection.ToolReject{Code: policycode.GitPathDenied, Data: map[string]any{"path": raw, "tool": p.command.spec.Name}}
		}
		out = append(out, filepath.ToSlash(rel))
	}
	return out, nil
}

// restoreDiffs are the comparisons whose differences a restore takes back: the
// working tree, the index, or both with what they are restored from.
func restoreDiffs(source string, staged, worktree bool) [][]string {
	from := func(args ...string) []string {
		if source != "" {
			args = append(args, source)
		} else if staged && worktree {
			args = append(args, "HEAD")
		}
		return args
	}
	var diffs [][]string
	if worktree || !staged {
		diffs = append(diffs, from())
	}
	if staged {
		diffs = append(diffs, from("--cached"))
	}
	return diffs
}

// expandRestorePaths names the files that a restore of a folder changes. Git
// refuses a file it does not track by name, and leaves one in a folder alone.
func expandRestorePaths(ctx context.Context, p Prepared, dir, repoRoot string, rawPaths []string, diffs [][]string) ([]string, error) {
	rels, err := repoRelPaths(ctx, p, dir, repoRoot, rawPaths)
	if err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	var out []string
	add := func(rel string) {
		if rel = filepath.ToSlash(rel); rel != "" && rel != "." && !seen[rel] {
			seen[rel] = true
			out = append(out, rel)
		}
	}
	for _, rel := range rels {
		full := filepath.Join(repoRoot, filepath.FromSlash(rel))
		info, statErr := os.Lstat(full)
		if rel != "." && (statErr != nil || !info.IsDir()) {
			add(rel)
			continue
		}
		if err := p.prepareWorktree(ctx); err != nil {
			return nil, err
		}
		finding, err := gitexec.FindingChanges(ctx)
		if err != nil {
			return nil, err
		}
		for _, diff := range diffs {
			args := append([]string{"diff", "--name-only", "-z"}, diff...)
			var names bytes.Buffer
			diagnostics, code, err := (git.CommandReader{}).ReadCommand(finding, repoRoot, append(args, "--", ":(literal)"+rel), []string{"diff.renames=false"}, &names)
			if err != nil {
				return nil, err
			}
			if code != 0 {
				return nil, errors.New(strings.TrimPrefix(strings.TrimSpace(string(diagnostics)), "fatal: "))
			}
			for _, name := range strings.Split(names.String(), "\x00") {
				add(name)
			}
		}
	}
	sort.Strings(out)
	return out, nil
}

func expandStashPaths(ctx context.Context, p Prepared, dir, repoRoot string, rawPaths []string, includeUntracked bool) ([]string, error) {
	rels, err := repoRelPaths(ctx, p, dir, repoRoot, rawPaths)
	if err != nil {
		return nil, err
	}
	if err := p.prepareWorktree(ctx); err != nil {
		return nil, err
	}
	status, err := p.owners.Git.Status(ctx, repoRoot)
	if err != nil {
		return nil, err
	}
	var dirty []string
	for _, f := range status.Files {
		if strings.HasPrefix(f.Status, "!") {
			continue
		}
		if !includeUntracked && f.Status == "??" {
			continue
		}
		dirty = append(dirty, filepath.ToSlash(f.Path))
	}
	if len(rels) == 0 {
		return dirty, nil
	}
	seen := map[string]bool{}
	var out []string
	for _, rel := range rels {
		if rel == "." {
			for _, d := range dirty {
				if !seen[d] {
					seen[d] = true
					out = append(out, d)
				}
			}
			continue
		}
		full := filepath.Join(repoRoot, filepath.FromSlash(rel))
		if info, statErr := os.Stat(full); statErr == nil && info.IsDir() {
			for _, d := range dirty {
				if matchesDirPrefix(d, rel) && !seen[d] {
					seen[d] = true
					out = append(out, d)
				}
			}
			continue
		}
		if !seen[rel] {
			seen[rel] = true
			out = append(out, rel)
		}
	}
	return out, nil
}

func matchesDirPrefix(path, dirRel string) bool {
	if dirRel == "." || dirRel == "" {
		return true
	}
	path = filepath.ToSlash(path)
	dirRel = strings.TrimSuffix(filepath.ToSlash(dirRel), "/")
	return path == dirRel || strings.HasPrefix(path, dirRel+"/")
}

func withRepoRoot(tc tools.ToolContext, repoRoot string) (tools.ToolContext, error) {
	cleanRepo := filepath.Clean(repoRoot)
	if tc.Source.WorkerBranchRoot != "" {
		// Policy and history use the original project roots. Select the project
		// without replacing its path with the worker's private directory.
		root, rel, ok := tc.SourceLocation(cleanRepo)
		if !ok || rel != "." {
			return tc, &toolrejection.ToolReject{Code: policycode.GitPathDenied, Data: map[string]any{"path": repoRoot, "tool": "git"}}
		}
		tc.Source.ActiveRootID = root.ID
		return tc, nil
	}
	if filepath.Clean(tc.ActiveRootPath()) == cleanRepo {
		return tc, nil
	}
	for _, root := range tc.Source.Roots {
		if !root.External && !root.Outside && filepath.Clean(root.Path) == cleanRepo {
			tc.Source.ActiveRootID = root.ID
			return tc, nil
		}
	}
	roots := append([]projectroot.RootRef(nil), tc.Source.Roots...)
	// Scope mutations to the attached root containing repoRoot so policy checks address that root.
	matchIdx := -1
	matchLen := -1
	for i := range roots {
		rootClean := filepath.Clean(roots[i].Path)
		rel, err := filepath.Rel(rootClean, cleanRepo)
		if err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && len(rootClean) > matchLen {
			matchIdx = i
			matchLen = len(rootClean)
		}
	}
	if matchIdx >= 0 {
		roots[matchIdx].Path = cleanRepo
		tc.Source.ActiveRootID = roots[matchIdx].ID
	} else {
		// A repository in scratch or an approved folder is not the project's.
		roots = append(roots, projectroot.RootRef{ID: projectroot.OutsideRepositoryRootID, Path: cleanRepo, External: true})
		tc.Source.ActiveRootID = projectroot.OutsideRepositoryRootID
	}
	tc.Source.Roots = roots
	return tc, nil
}
