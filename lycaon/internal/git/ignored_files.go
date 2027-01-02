package git

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/lycaon/lycaon/internal/gitargv"
	"github.com/lycaon/lycaon/internal/gitexec"
	"github.com/lycaon/lycaon/internal/gitrepo"
	"github.com/lycaon/lycaon/internal/gitstate"
	"github.com/lycaon/lycaon/internal/sourceblob"
)

// folderWrites is what a change will do to the files in a folder.
type folderWrites struct {
	// paths are relative to the repository's root.
	paths []string
	// left reads what the change leaves at the given paths. It is nil when that
	// is unknown, or when the change may still be taken back.
	left func(ctx context.Context, paths []string) (operationIndex, error)
	// shows reports whether the review lists the file at a path. It is nil for a
	// change that may replace no ignored file at all.
	shows func(path string) bool
}

// names reports whether the change writes path, a file below it, or a file
// replacing a folder above it.
func (w folderWrites) names(path string) bool {
	return slices.ContainsFunc(w.paths, func(written string) bool {
		return written == path || strings.HasPrefix(written, path+"/") || strings.HasPrefix(path, written+"/")
	})
}

// refuseReplacingIgnored stops a change before it begins when it would take an
// ignored file from the folder and the person could not get it back. Git
// replaces such a file without asking.
func refuseReplacingIgnored(ctx context.Context, dir string, writes folderWrites) error {
	replaced, err := replacedIgnoredFiles(ctx, dir, writes)
	if err != nil {
		return err
	}
	lost := map[RefusalReason][]string{}
	for _, path := range replaced {
		reason := RefusedIgnoredFilesInTheWay
		if writes.shows != nil {
			if reason, err = ignoredFileLoss(ctx, dir, path, writes.shows); err != nil {
				return err
			}
		}
		if reason != "" {
			lost[reason] = append(lost[reason], path)
		}
	}
	if paths := lost[RefusedIgnoredFilesInTheWay]; len(paths) > 0 {
		return operationRefusal(RefusedIgnoredFilesInTheWay, paths...)
	}
	if paths := lost[RefusedIgnoredFilesNotShown]; len(paths) > 0 {
		return operationRefusal(RefusedIgnoredFilesNotShown, paths...)
	}
	if paths := lost[RefusedIgnoredFilesUnreadable]; len(paths) > 0 {
		return operationRefusal(RefusedIgnoredFilesUnreadable, paths...)
	}
	if paths := lost[RefusedIgnoredFilesTooLarge]; len(paths) > 0 {
		return operationRefusal(RefusedIgnoredFilesTooLarge, paths...)
	}
	if paths := lost[RefusedIgnoredFilesNotKept]; len(paths) > 0 {
		return operationRefusal(RefusedIgnoredFilesNotKept, paths...)
	}
	return nil
}

// ignoredFileLoss says why the person could not get back the file at path,
// relative to the repository's root, or nothing when a rewind returns it.
func ignoredFileLoss(ctx context.Context, dir, path string, shows func(string) bool) (RefusalReason, error) {
	repo, err := gitrepo.Discover(dir)
	if err != nil {
		return "", err
	}
	full := filepath.Join(repo.Root, filepath.FromSlash(path))
	info, err := os.Lstat(full)
	if err != nil {
		return "", err
	}
	link := info.Mode()&os.ModeSymlink != 0
	if !link && !info.Mode().IsRegular() || !shows(path) {
		return RefusedIgnoredFilesNotShown, nil
	}
	if !link {
		if info.Size() > sourceblob.MaxRevisionContentBytes {
			return RefusedIgnoredFilesTooLarge, nil
		}
		if readable, err := canRead(full); err != nil || !readable {
			return RefusedIgnoredFilesUnreadable, err
		}
	}
	rel, err := filepath.Rel(gitrepo.CanonicalDir(dir), filepath.Join(gitrepo.CanonicalDir(repo.Root), filepath.FromSlash(path)))
	if err != nil {
		return "", err
	}
	kept, err := gitstate.KeepsContent(ctx, dir, filepath.ToSlash(rel))
	if err != nil || kept {
		return "", err
	}
	return RefusedIgnoredFilesNotKept, nil
}

func canRead(path string) (bool, error) {
	file, err := gitrepo.File(path).Open()
	if errors.Is(err, fs.ErrPermission) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, file.Close()
}

// replacedIgnoredFiles are the ignored files the change replaces with other
// content, and the folders holding some that give way.
func replacedIgnoredFiles(ctx context.Context, dir string, writes folderWrites) ([]string, error) {
	repo, err := gitrepo.Discover(dir)
	if err != nil {
		return nil, err
	}
	folder := folderNames{root: repo.Root, names: map[string][]fs.DirEntry{}}
	// The place that gives way, by each file in it.
	places := map[string]string{}
	var input strings.Builder
	for _, path := range uniquePaths(writes.paths) {
		place, files, err := folder.inTheWay(path)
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
	// With the index, Git calls no path ignored that has tracked files below it.
	out, code, err := gitexec.Run(ctx, repo.Root, []string{"check-ignore", "--no-index", "-z", "--stdin"}, opts)
	if err != nil {
		return nil, err
	}
	if code != 0 && code != 1 {
		return nil, fmt.Errorf("find ignored files: %s", strings.TrimSpace(string(out)))
	}
	matching := map[string]string{}
	for file := range strings.SplitSeq(string(out), "\x00") {
		file = strings.TrimPrefix(file, "./")
		if place, ok := places[file]; ok {
			matching[file] = place
		}
	}
	if len(matching) == 0 {
		return nil, nil
	}
	tracked, err := readOperationIndex(ctx, repo.Root, hermeticOpts(0), uniquePaths(slices.Collect(maps.Values(matching)))...)
	if err != nil {
		return nil, err
	}
	for key := range tracked {
		delete(matching, key.path)
	}
	var replaced []string
	if writes.shows != nil {
		replaced = slices.Collect(maps.Keys(matching))
	} else {
		replaced = slices.Collect(maps.Values(matching))
	}
	return withoutUnchanged(ctx, repo.Root, writes, uniquePaths(replaced))
}

// withoutUnchanged drops the files the change leaves with the content and mode
// they have now.
func withoutUnchanged(ctx context.Context, root string, writes folderWrites, replaced []string) ([]string, error) {
	var regular []string
	modes := map[string]os.FileMode{}
	for _, path := range replaced {
		info, err := os.Lstat(filepath.Join(root, filepath.FromSlash(path)))
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return nil, err
		}
		// git hash-object reads one path a line.
		if err == nil && info.Mode().IsRegular() && !strings.Contains(path, "\n") && slices.Contains(writes.paths, path) {
			readable, err := canRead(filepath.Join(root, filepath.FromSlash(path)))
			if err != nil {
				return nil, err
			}
			if readable {
				regular = append(regular, path)
				modes[path] = gitFileMode(info.Mode())
			}
		}
	}
	if writes.left == nil || len(regular) == 0 {
		return replaced, nil
	}
	left, err := writes.left(ctx, regular)
	if err != nil {
		return nil, err
	}
	opts := hermeticOpts(0)
	opts.Input = []byte(strings.Join(regular, "\n") + "\n")
	out, err := restoreGit(ctx, root, opts, "hash-object", "--stdin-paths")
	if err != nil {
		return nil, err
	}
	contents := strings.Fields(string(out))
	if len(contents) != len(regular) {
		return nil, fmt.Errorf("compare ignored files: %d answers for %d files", len(contents), len(regular))
	}
	unchanged := map[string]bool{}
	for i, path := range regular {
		unchanged[path] = left[operationIndexKey{path: path}] == operationIndexEntry{oid: contents[i], mode: modes[path]}
	}
	return slices.DeleteFunc(replaced, func(path string) bool { return unchanged[path] }), nil
}

// treeLeft reads the files of a tree.
func treeLeft(dir, tree string) func(context.Context, []string) (operationIndex, error) {
	return func(ctx context.Context, paths []string) (operationIndex, error) {
		repo, err := gitrepo.Discover(dir)
		if err != nil {
			return nil, err
		}
		left := operationIndex{}
		args := append([]string{"--literal-pathspecs", "ls-tree", "-r", "-z", tree, "--"}, paths...)
		return left, gitexec.RunRecords(ctx, repo.Root, args, hermeticOpts(0), func(raw []byte) error {
			meta, path, ok := strings.Cut(string(raw), "\t")
			fields := strings.Fields(meta)
			if !ok || len(fields) != 3 {
				return errors.New("malformed Git tree entry")
			}
			mode, err := strconv.ParseUint(fields[0], 8, 32)
			if err != nil {
				return err
			}
			left[operationIndexKey{path: path}] = operationIndexEntry{oid: fields[2], mode: indexModeToFileMode(uint32(mode))}
			return nil
		})
	}
}

// folderNames finds files by the names they have on disk, which can differ in
// case from the name Git writes.
type folderNames struct {
	root  string
	names map[string][]fs.DirEntry
}

// onDisk is the name in folder of the file info describes, asked for as name.
func (f folderNames) onDisk(folder, name string, info fs.FileInfo) (string, error) {
	full := filepath.Join(f.root, filepath.FromSlash(folder))
	entries, ok := f.names[folder]
	if !ok {
		var err error
		if entries, err = os.ReadDir(full); err != nil {
			return "", err
		}
		f.names[folder] = entries
	}
	if _, exact := slices.BinarySearchFunc(entries, name, func(entry fs.DirEntry, name string) int {
		return strings.Compare(entry.Name(), name)
	}); exact {
		return name, nil
	}
	for _, entry := range entries {
		if there, err := entry.Info(); err == nil && os.SameFile(there, info) {
			return entry.Name(), nil
		}
	}
	return name, nil
}

// inTheWay finds what gives way when path is written: the file there, the
// files in a folder there, or a file where path needs a folder.
func (f folderNames) inTheWay(path string) (string, []string, error) {
	place := ""
	for name := range strings.SplitSeq(path, "/") {
		info, err := os.Lstat(filepath.Join(f.root, filepath.FromSlash(place), name))
		if errors.Is(err, fs.ErrNotExist) {
			return "", nil, nil
		}
		if err != nil {
			return "", nil, err
		}
		if name, err = f.onDisk(place, name, info); err != nil {
			return "", nil, err
		}
		place = strings.TrimPrefix(place+"/"+name, "/")
		if !info.IsDir() {
			return place, []string{place}, nil
		}
	}
	files, err := filesInFolder(f.root, filepath.Join(f.root, filepath.FromSlash(place)))
	return place, files, err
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
			if _, statErr := os.Lstat(filepath.Join(full, ".git")); statErr == nil {
				nested = true
			} else if errors.Is(statErr, fs.ErrNotExist) {
				return nil
			} else {
				return statErr
			}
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

// switchWrites is what going from the current commit to tree writes.
func switchWrites(ctx context.Context, dir, tree string) (folderWrites, error) {
	paths, err := switchedPaths(ctx, dir, tree)
	return folderWrites{paths: paths, left: treeLeft(dir, tree)}, err
}

// overwrites is what putting tree, or without one the index, into the checkout
// writes.
func overwrites(ctx context.Context, dir, tree string, paths ...string) (folderWrites, error) {
	written, err := overwrittenPaths(ctx, dir, tree, paths...)
	writes := folderWrites{paths: written}
	if tree != "" {
		writes.left = treeLeft(dir, tree)
	}
	return writes, err
}

// stashWrites is what saving a stash writes: it puts HEAD back, also for a file
// that is no longer in the index.
func stashWrites(ctx context.Context, dir string, paths ...string) (folderWrites, error) {
	return overwrites(ctx, dir, "HEAD", paths...)
}

// mergeWrites is what merging source writes. A merge that would conflict is
// that conflict, found without touching the checkout.
func mergeWrites(ctx context.Context, dir, source string) (folderWrites, error) {
	out, code, err := gitexec.Run(ctx, dir, []string{"merge-tree", "--write-tree", "--no-messages", "--name-only", "-z", gitargv.EndOfOptions, "HEAD", source}, hermeticOpts(0))
	if err != nil {
		return folderWrites{}, err
	}
	tree, conflicts, _ := strings.Cut(string(out), "\x00")
	switch {
	case code == 0 && validObjectID(tree):
		return switchWrites(ctx, dir, tree)
	case code == 1 && validObjectID(tree):
		return folderWrites{}, &MergeConflictError{Paths: splitNullTerminatedPaths([]byte(conflicts))}
	}
	// Git says itself why it cannot merge these.
	paths, err := switchedPaths(ctx, dir, source)
	return folderWrites{paths: paths}, err
}

// branchWrites is what switching to branch writes. Git makes a branch that
// exists only on a remote.
func branchWrites(ctx context.Context, dir, branch string) (folderWrites, error) {
	for _, name := range []string{"refs/heads/" + branch, branch} {
		oid, err := ResolveOptionalObject(ctx, dir, name+"^{commit}")
		if err != nil {
			return folderWrites{}, err
		}
		if oid != "" {
			return switchWrites(ctx, dir, oid)
		}
	}
	out, err := restoreGit(ctx, dir, hermeticOpts(0), "for-each-ref", "--format=%(objectname)", "refs/remotes/*/"+branch)
	if err != nil {
		return folderWrites{}, err
	}
	remote := strings.Fields(string(out))
	if len(remote) == 1 {
		return switchWrites(ctx, dir, remote[0])
	}
	var writes folderWrites
	for _, oid := range remote {
		paths, err := switchedPaths(ctx, dir, oid)
		if err != nil {
			return folderWrites{}, err
		}
		writes.paths = append(writes.paths, paths...)
	}
	return writes, nil
}

// folderWrites is what the rehearsed operation does to the folder. Conflicts
// can still be taken back, and with them the files the operation brought.
func (p *preparedOperation) folderWrites() folderWrites {
	writes := folderWrites{paths: p.written}
	if p.result.Status != OperationConflicts {
		writes.left = func(ctx context.Context, paths []string) (operationIndex, error) {
			return readOperationIndex(ctx, filepath.Join(p.scratch, "repository"), hermeticOpts(0), paths...)
		}
	}
	return writes
}

// writtenPaths are the paths the rehearsed operation writes, including those a
// sequence of commits writes only on its way.
func (p *preparedOperation) writtenPaths(ctx context.Context, root, scratch string, before, after operationIndex, end RepositoryState) ([]string, error) {
	r := p.request
	if r.indexOnly() || r.Kind == "clean" {
		return nil, nil
	}
	if r.Kind == "reset" {
		switch r.Mode {
		case "hard", "merge", "keep":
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
	if r.overwrites() {
		if err := add(overwrittenPaths(ctx, root, "", r.Paths...)); err != nil {
			return nil, err
		}
	}
	if r.Kind == "stash" {
		if r.Action == "save" {
			writes, err := stashWrites(ctx, root, r.Paths...)
			return written, add(writes.paths, err)
		}
		return written, add(p.stashedUntracked(ctx, root))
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
