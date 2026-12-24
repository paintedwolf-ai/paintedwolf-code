package git

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/lycaon/lycaon/internal/gitargv"
	"github.com/lycaon/lycaon/internal/gitexec"
	"github.com/lycaon/lycaon/internal/gitrepo"
)

// ReasonIgnoredFilesInTheWay refuses a change that would replace files only
// this folder holds.
const ReasonIgnoredFilesInTheWay = "ignored_files_in_the_way"

// refuseReplacingIgnored stops a change before it begins when one of the paths
// it writes holds an ignored file. Git replaces such a file without asking.
func refuseReplacingIgnored(ctx context.Context, dir string, written []string) error {
	replaced, err := replacedIgnoredFiles(ctx, dir, written)
	if err != nil {
		return err
	}
	if len(replaced) > 0 {
		return operationRefusal(ReasonIgnoredFilesInTheWay, replaced...)
	}
	return nil
}

// replacedIgnoredFiles are the ignored files, and the folders holding some,
// that give way when written, relative to the repository's root, is written.
func replacedIgnoredFiles(ctx context.Context, dir string, written []string) ([]string, error) {
	repo, ok := gitrepo.Discover(dir)
	if !ok {
		return nil, ErrNotRepository
	}
	// The place that gives way, by each file in it.
	places := map[string]string{}
	var input strings.Builder
	for _, path := range uniquePaths(written) {
		place, files, err := filesInTheWay(repo.Root, path)
		if err != nil {
			return nil, err
		}
		for _, file := range files {
			if _, seen := places[file]; !seen {
				places[file] = place
				// The prefix keeps a leading colon from being read as pathspec magic.
				input.WriteString("./" + file + "\x00")
			}
		}
	}
	if len(places) == 0 {
		return nil, nil
	}
	opts := hermeticOpts(0)
	opts.Input = []byte(input.String())
	out, code, err := gitexec.Run(ctx, repo.Root, []string{"check-ignore", "-z", "--stdin"}, opts)
	if err != nil {
		return nil, err
	}
	if code != 0 && code != 1 {
		return nil, fmt.Errorf("find ignored files: %s", strings.TrimSpace(string(out)))
	}
	var replaced []string
	for file := range strings.SplitSeq(string(out), "\x00") {
		if place, ok := places[strings.TrimPrefix(file, "./")]; ok {
			replaced = append(replaced, place)
		}
	}
	return uniquePaths(replaced), nil
}

// filesInTheWay finds what gives way when path is written: the file there, the
// files in a folder there, or a file where path needs a folder.
func filesInTheWay(root, path string) (string, []string, error) {
	for end := range len(path) + 1 {
		if end < len(path) && path[end] != '/' {
			continue
		}
		place := path[:end]
		full := filepath.Join(root, filepath.FromSlash(place))
		info, err := os.Lstat(full)
		if errors.Is(err, fs.ErrNotExist) {
			return "", nil, nil
		}
		if err != nil {
			return "", nil, err
		}
		if !info.IsDir() {
			return place, []string{place}, nil
		}
		if end == len(path) {
			files, err := filesInFolder(root, full)
			return place, files, err
		}
	}
	return "", nil, nil
}

func filesInFolder(root, folder string) ([]string, error) {
	// Git leaves a submodule's folder alone.
	if _, err := os.Lstat(filepath.Join(folder, ".git")); err == nil {
		return nil, nil
	}
	var files []string
	err := filepath.WalkDir(folder, func(full string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		nested := false
		if entry.IsDir() {
			if _, err := os.Lstat(filepath.Join(full, ".git")); err != nil {
				return nil
			}
			nested = true
		}
		rel, err := filepath.Rel(root, full)
		if err != nil {
			return err
		}
		files = append(files, filepath.ToSlash(rel))
		if nested {
			return fs.SkipDir
		}
		return nil
	})
	return files, err
}

// switchedPaths are the paths that going from the current commit to tree writes.
func switchedPaths(ctx context.Context, dir, tree string) ([]string, error) {
	head, err := ResolveOptionalObject(ctx, dir, "HEAD^{commit}")
	if err != nil {
		return nil, err
	}
	if head == "" {
		return gitPaths(ctx, dir, "ls-tree", "-r", "--full-tree", "--name-only", "-z", tree)
	}
	return gitPaths(ctx, dir, "diff-tree", "-r", "--name-only", "--no-renames", "--diff-filter=d", "-z", head, tree, "--")
}

// overwrittenPaths are the paths that putting tree into the checkout writes,
// whatever stands there now. Without a tree the index is put back.
func overwrittenPaths(ctx context.Context, dir, tree string, paths ...string) ([]string, error) {
	args := []string{"diff-files", "--name-only", "-z", "--"}
	if tree != "" {
		args = []string{"diff-index", "--name-only", "--no-renames", "--diff-filter=a", "-z", tree, "--"}
	}
	return gitPaths(ctx, dir, append(args, paths...)...)
}

// mergedPaths are the paths that merging source writes, conflicts included.
func mergedPaths(ctx context.Context, dir, source string) ([]string, error) {
	out, code, err := gitexec.Run(ctx, dir, []string{"merge-tree", "--write-tree", "--no-messages", gitargv.EndOfOptions, "HEAD", source}, hermeticOpts(0))
	if err != nil {
		return nil, err
	}
	tree := source
	if merged, _, _ := strings.Cut(string(out), "\n"); (code == 0 || code == 1) && validObjectID(merged) {
		tree = merged
	}
	return switchedPaths(ctx, dir, tree)
}

// branchPaths are the paths that switching to branch writes. Git makes a branch
// that exists only on a remote.
func branchPaths(ctx context.Context, dir, branch string) ([]string, error) {
	for _, name := range []string{"refs/heads/" + branch, branch} {
		oid, err := ResolveOptionalObject(ctx, dir, name+"^{commit}")
		if err != nil {
			return nil, err
		}
		if oid != "" {
			return switchedPaths(ctx, dir, oid)
		}
	}
	out, err := restoreGit(ctx, dir, hermeticOpts(0), "for-each-ref", "--format=%(objectname)", "refs/remotes/*/"+branch)
	if err != nil {
		return nil, err
	}
	var written []string
	for _, oid := range strings.Fields(string(out)) {
		paths, err := switchedPaths(ctx, dir, oid)
		if err != nil {
			return nil, err
		}
		written = append(written, paths...)
	}
	return written, nil
}

// writtenPaths are the paths the rehearsed operation writes, including those a
// sequence of commits writes only on its way.
func (p *preparedOperation) writtenPaths(ctx context.Context, root, scratch string, before, after operationIndex, end RepositoryState) ([]string, error) {
	r := p.request
	if r.indexOnly() || r.Kind == "clean" {
		return nil, nil
	}
	forced := r.Kind == "checkout" && r.Action == "paths" || r.Kind == "stash" && r.Action == "save"
	if r.Kind == "reset" {
		switch r.Mode {
		case "hard":
			forced = true
		case "merge", "keep":
		default:
			return nil, nil
		}
	}
	var written []string
	for key, entry := range after {
		if before[key] != entry {
			written = append(written, key.path)
		}
	}
	add := func(paths []string, err error) error {
		written = append(written, paths...)
		return err
	}
	if forced {
		if err := add(overwrittenPaths(ctx, root, "", r.Paths...)); err != nil {
			return nil, err
		}
	}
	if _, sequence := sequenceKinds[r.Kind]; !sequence || r.Action == actionAbort || p.result.Status == OperationNoOp || p.result.Before.Head == "" {
		return written, nil
	}
	from := p.result.Before.Head
	if !r.continuing() {
		args := []string{"log", "--no-walk", "-m", "--format=", "--name-only", "--no-renames", "-z"}
		for _, oid := range p.refs {
			if r.Kind == "rebase" {
				from = oid
				if err := add(switchedPaths(ctx, root, oid)); err != nil {
					return nil, err
				}
			}
			args = append(args, oid)
		}
		if r.Kind != "rebase" {
			return written, add(gitPaths(ctx, root, append(args, "--")...))
		}
	}
	return written, add(gitPaths(ctx, scratch, "log", "--format=", "--name-only", "--no-renames", "--diff-filter=d", "-z", from+".."+end.Head, "--"))
}
