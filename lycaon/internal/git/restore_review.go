package git

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"syscall"

	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/gitexec"
	"github.com/lycaon/lycaon/internal/gitlease"
	"github.com/lycaon/lycaon/internal/gitrepo"
	"github.com/lycaon/lycaon/internal/gitstate"
	"github.com/lycaon/lycaon/internal/sourceblob"
)

// RestorePathLimitError reports a restore that changes more files than one call
// may.
type RestorePathLimitError struct {
	Count int
	Max   int
}

func (e *RestorePathLimitError) Error() string {
	return fmt.Sprintf("git restore changes %d files; the maximum is %d", e.Count, e.Max)
}

// RestoreFile describes one exact file Git will restore, including index-only changes.
type RestoreFile struct {
	Path          string
	IndexOnly     bool
	IndexStage    int
	Before, After RestoreContent
	// Blocker names the link or file that stands where Path needs a folder,
	// relative to the project.
	Blocker string
}

type RestoreContent struct {
	// ObjectID identifies metadata-only index content whose bytes were not read.
	ObjectID string
	Bytes    []byte
	SHA256   string
	Size     int64
	// Mode is a Git file mode; see gitFileMode.
	Mode   os.FileMode
	Exists bool
}

// openReviewed returns the context in which Git changes the files that a review
// let pass, with the folders that it makes or empties on the way to them. Where
// the index takes the content on disk, Git reads the file.
func openReviewed(ctx context.Context, open func(ctx context.Context, reads, writes []string) (context.Context, error), root string, files []RestoreFile, indexReads bool) (context.Context, error) {
	if open == nil {
		return ctx, nil
	}
	seen := map[string]bool{root: true}
	var reads, writes []string
	for _, file := range files {
		place := filepath.Join(root, filepath.FromSlash(file.Path))
		if file.IndexOnly {
			if indexReads && file.After.Exists {
				reads = append(reads, place)
			}
			continue
		}
		writes = append(writes, place)
		for folder := filepath.Dir(place); !seen[folder] && len(folder) > len(root); folder = filepath.Dir(folder) {
			if _, err := os.Lstat(folder); err == nil && file.After.Exists {
				break
			}
			seen[folder] = true
			writes = append(writes, folder)
		}
	}
	return open(ctx, reads, writes)
}

// gitFileMode reduces a mode to what Git records: a symlink, a submodule, or a
// regular file that is or is not executable. Other permission bits follow the
// umask, so a file Git rewrites can differ in them without changing.
func gitFileMode(mode os.FileMode) os.FileMode {
	switch {
	case mode&os.ModeSymlink != 0:
		return os.ModeSymlink | 0o777
	case mode&os.ModeDir != 0:
		return os.ModeDir | 0o755
	case mode&0o111 != 0:
		return 0o755
	default:
		return 0o644
	}
}

type restoreReview struct {
	source, indexTree, scratch string
	// close removes scratch.
	close        func()
	files        []RestoreFile
	inputs       map[string]RestoreContent
	previewBytes int64
	// changed lists each file the restore changes once; a replaced blocker that
	// neither side records is only in files.
	changed []string
	// named are the changed files that Git is told to restore.
	named []string
	// index and stored are the candidates' entries in the index and the source.
	index, stored operationIndex
	// replaced is the last blocker listed; files are visited in order.
	replaced string
	// folders are the files of each folder that the restore replaces by a file.
	folders map[string][]string
	// prefix is the project's folder in the repository at top.
	top, prefix string
	// unstaged is the last such blocker whose index entry was looked up.
	unstaged string
}

// shows reports whether the review lists the file at path, relative to the
// repository's root.
func (r *restoreReview) shows(path string) bool {
	return slices.ContainsFunc(r.files, func(file RestoreFile) bool {
		return !file.IndexOnly && filepath.ToSlash(filepath.Join(r.prefix, file.Path)) == path
	})
}

// worktreePaths names each worktree file the restore writes or removes.
func (r *restoreReview) worktreePaths() []string {
	var paths []string
	for _, file := range r.files {
		if !file.IndexOnly {
			paths = append(paths, file.Path)
		}
	}
	return paths
}

func restoreGit(ctx context.Context, dir string, opts gitexec.Opts, args ...string) ([]byte, error) {
	out, code, err := gitexec.Run(ctx, dir, args, opts)
	return gitOutput(out, code, err)
}

// changeGit is restoreGit for a command that changes a repository or an index.
func changeGit(effect gitstate.Effect, dir string, opts gitexec.Opts, args ...string) ([]byte, error) {
	out, code, err := gitexec.Change(effect, dir, args, opts)
	return gitOutput(out, code, err)
}

func gitOutput(out []byte, code int, err error) ([]byte, error) {
	if err != nil {
		return nil, err
	}
	if code != 0 {
		return nil, fmt.Errorf("prepare Git restore: %s", strings.TrimSpace(string(out)))
	}
	return out, nil
}

func prepareRestoreReview(ctx context.Context, dir, source string, mode restoreMode, paths []string) (*restoreReview, error) {
	release, err := gitlease.Repository(ctx, dir)
	if err != nil {
		return nil, err
	}
	defer release()
	repo, err := discoverRepo(dir)
	if err != nil {
		return nil, err
	}
	scratch, remove, err := gitexec.MakeScratch(ctx, "restore-review-*")
	if err != nil {
		return nil, err
	}
	r := &restoreReview{scratch: scratch, close: remove, inputs: make(map[string]RestoreContent), folders: make(map[string][]string)}
	if r.indexTree, err = r.readIndexTree(ctx, dir); err != nil {
		r.close()
		// Git writes no tree from an index with conflicts.
		if conflicts, listErr := gitPaths(ctx, dir, "diff", "--name-only", "--diff-filter=U", "-z", "--"); listErr == nil && len(conflicts) > 0 {
			return nil, operationRefusal(RefusedUnresolvedConflicts, conflicts...)
		}
		return nil, err
	}
	if source == "" {
		mode.fromIndex = true
		source = r.indexTree
	}
	frozen, err := restoreGit(ctx, dir, hermeticOpts(0), "rev-parse", "--verify", "--end-of-options", source+"^{tree}")
	if err != nil {
		r.close()
		return nil, err
	}
	r.source = strings.TrimSpace(string(frozen))
	for _, path := range append(repo.LocalConfigFiles(), filepath.Join(repo.CommonDir, "info", "attributes")) {
		if err := r.captureInput(path); err != nil {
			r.close()
			return nil, err
		}
	}
	if err := r.prepareFiles(ctx, dir, mode, paths); err != nil {
		r.close()
		return nil, err
	}
	if err := r.validate(ctx, dir); err != nil {
		r.close()
		return nil, err
	}
	return r, nil
}

// readIndexTree names the tree of the checkout's index. It reads a copy,
// because Git rewrites the index it makes a tree of.
func (r *restoreReview) readIndexTree(ctx context.Context, dir string) (string, error) {
	repo, err := gitrepo.Discover(dir)
	if err != nil {
		return "", err
	}
	opts := hermeticOpts(0)
	opts.IndexFile = filepath.Join(r.scratch, "live.index")
	if err := copyIndexFile(filepath.Join(repo.GitDir, "index"), opts.IndexFile); err != nil {
		return "", err
	}
	tree, err := restoreGit(ctx, dir, opts, "write-tree")
	return strings.TrimSpace(string(tree)), err
}

type restoreMode struct{ staged, worktree, fromIndex, checkout bool }

func (m restoreMode) checkLimit(files int) error {
	if !m.checkout && files > DefaultGitRestoreMaxPaths {
		return &RestorePathLimitError{Count: files, Max: DefaultGitRestoreMaxPaths}
	}
	return nil
}

// prepareFiles lists the files that differ from the source on the sides the
// mode restores, at or below the given paths.
func (r *restoreReview) prepareFiles(ctx context.Context, dir string, mode restoreMode, paths []string) error {
	top, ok, _ := probeToplevel(ctx, dir)
	if !ok {
		return fmt.Errorf("restore repository root is unavailable")
	}
	canonicalDir, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return err
	}
	prefix, err := filepath.Rel(top, canonicalDir)
	if err != nil {
		return err
	}
	r.top, r.prefix = top, prefix
	selected := make([]string, 0, len(paths))
	for _, path := range paths {
		selected = append(selected, filepath.ToSlash(filepath.Join(prefix, path)))
	}
	scope, err := r.restoreScope(ctx, top, mode, selected)
	if err != nil {
		return err
	}
	if r.index, err = readIndexFiles(ctx, top, hermeticOpts(0), scope.candidates); err != nil {
		return err
	}
	if r.stored, err = readIndexFiles(ctx, top, r.sourceOpts(), scope.candidates); err != nil {
		return err
	}
	var restored map[string]RestoreContent
	if mode.worktree {
		if restored, err = r.restoredContents(gitstate.Rehearse(ctx), top, scope); err != nil {
			return err
		}
	}
	for _, path := range scope.candidates {
		rel, err := filepath.Rel(prefix, filepath.FromSlash(path))
		if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return fmt.Errorf("restore target is outside the project")
		}
		changed := len(r.changed)
		if mode.worktree {
			file, err := r.worktreeChange(top, prefix, restored[path], path, scope)
			if err != nil {
				return err
			}
			file.Path = filepath.ToSlash(rel)
			r.appendChange(file)
		}
		if mode.staged {
			before, err := readRestoreEntry(ctx, top, r.index[operationIndexKey{path: path}])
			if err != nil {
				return err
			}
			after, err := readRestoreEntry(ctx, top, r.stored[operationIndexKey{path: path}])
			if err != nil {
				return err
			}
			blocker, err := fspath.FolderBlocker(canonicalDir, rel)
			if err != nil {
				return err
			}
			if blocker != "" && after.Exists {
				if err := r.appendUnstaged(ctx, top, prefix, filepath.Join(prefix, blocker), scope); err != nil {
					return err
				}
			}
			r.appendChange(RestoreFile{Path: filepath.ToSlash(rel), IndexOnly: true, Before: before, After: after, Blocker: blocker})
		}
		// Git removes a file below one that it restores, and then no longer finds it.
		if len(r.changed) > changed && !scope.storedAbove(path) {
			r.named = append(r.named, filepath.ToSlash(rel))
		}
	}
	return mode.checkLimit(len(r.changed))
}

// worktreeChange compares the file Git would find at path with the source's
// version, and lists the link or file that Git removes to make its folder.
func (r *restoreReview) worktreeChange(top, prefix string, after RestoreContent, path string, scope restoreScope) (RestoreFile, error) {
	module := r.stored[operationIndexKey{path: path}].mode.IsDir()
	if folderAt(top, path) {
		// Git leaves a folder that the source lacks or has as a submodule.
		if !scope.stored[path] || module {
			return RestoreFile{}, nil
		}
		if err := r.appendFolder(top, prefix, path, scope); err != nil {
			return RestoreFile{}, err
		}
	}
	if !scope.stored[path] && r.index[operationIndexKey{path: path}].mode.IsDir() {
		return RestoreFile{}, nil
	}
	before, blocker, err := r.readWorktree(top, path, path)
	if err != nil {
		return RestoreFile{}, err
	}
	file := RestoreFile{Before: before}
	if scope.stored[path] && !module {
		file.After = after
	}
	if blocker == "" {
		return file, nil
	}
	// A recorded blocker is a candidate of its own.
	if blocker != r.replaced && (file.After.Exists || module) && !slices.Contains(scope.candidates, filepath.ToSlash(blocker)) {
		if err := r.appendReplaced(top, prefix, blocker); err != nil {
			return RestoreFile{}, err
		}
	}
	file.Blocker, err = filepath.Rel(prefix, blocker)
	return file, err
}

// readIndexFiles reads the entries of exact paths from an index.
func readIndexFiles(ctx context.Context, top string, opts gitexec.Opts, paths []string) (operationIndex, error) {
	entries := operationIndex{}
	// Bounded batches avoid argv limits.
	for batch := range slices.Chunk(paths, 100) {
		found, err := readOperationIndex(ctx, top, opts, batch...)
		if err != nil {
			return nil, err
		}
		maps.Copy(entries, found)
	}
	return entries, nil
}

// appendChange keeps a file whose content or mode the restore changes.
func (r *restoreReview) appendChange(file RestoreFile) {
	before, after := file.Before, file.After
	if before.Exists == after.Exists && before.Mode == after.Mode && before.SHA256 == after.SHA256 && before.ObjectID == after.ObjectID {
		return
	}
	if n := len(r.changed); n == 0 || r.changed[n-1] != file.Path {
		r.changed = append(r.changed, file.Path)
	}
	r.appendFile(file)
}

type restoreScope struct {
	// tracked and stored are the selected paths in the index and the source.
	tracked, stored map[string]bool
	candidates      []string
}

// storedAbove reports whether the source has a file where path needs a folder.
func (s restoreScope) storedAbove(path string) bool {
	for parent := filepath.Dir(path); parent != "."; parent = filepath.Dir(parent) {
		if s.stored[filepath.ToSlash(parent)] {
			return true
		}
	}
	return false
}

func (r *restoreReview) restoreScope(ctx context.Context, top string, mode restoreMode, selected []string) (restoreScope, error) {
	scope := restoreScope{tracked: map[string]bool{}, stored: map[string]bool{}}
	index, source := hermeticOpts(0), r.sourceOpts()
	if _, err := changeGit(gitstate.Rehearse(ctx), top, source, "read-tree", r.source); err != nil {
		return scope, err
	}
	within := map[string]bool{}
	for _, side := range []struct {
		opts  gitexec.Opts
		paths map[string]bool
	}{{index, scope.tracked}, {source, scope.stored}} {
		args := append([]string{"--literal-pathspecs", "ls-files", "-z", "--"}, selected...)
		if err := gitexec.RunRecords(ctx, top, args, side.opts, func(raw []byte) error {
			name := string(raw)
			side.paths[name] = true
			if mode.checkout && side.opts.IndexFile == "" {
				return nil
			}
			for ; !within[name]; name = filepath.ToSlash(filepath.Dir(name)) {
				within[name] = true
			}
			return nil
		}); err != nil {
			return scope, err
		}
	}
	candidates, differ := map[string]bool{}, map[string]bool{}
	for _, path := range selected {
		if !within[path] {
			return scope, fmt.Errorf("pathspec '%s' did not match any file(s) known to git", path)
		}
		// Git's comparison skips a file marked unchanged; a named file is read.
		if scope.stored[path] || scope.tracked[path] && !mode.fromIndex && !mode.checkout {
			candidates[path] = true
		}
	}
	// A submodule's own files are not restored.
	var sides [][]string
	if mode.worktree {
		sides = append(sides, []string{"--ignore-submodules=all"})
	}
	if mode.staged {
		sides = append(sides, []string{"--ignore-submodules=dirty", "--cached", "--ita-visible-in-index"})
	}
	for _, side := range sides {
		args := append([]string{"--literal-pathspecs", "diff", "--name-only", "--no-renames", "-z"}, side...)
		args = append(append(args, r.source, "--"), selected...)
		differing, err := gitPaths(ctx, top, args...)
		if err != nil {
			return scope, err
		}
		for _, path := range differing {
			// The index holds no content for an intent-to-add entry, so a restore
			// from the index leaves that file alone. A checkout leaves each file the
			// source lacks, unless a file it writes needs that place.
			if scope.stored[path] || !mode.fromIndex && (!mode.checkout || scope.storedAbove(path)) {
				candidates[path], differ[path] = true, true
			}
		}
	}
	// Refused before any content is read.
	if mode.worktree {
		if err := scope.checkFolders(top, differ); err != nil {
			return scope, err
		}
	}
	if err := mode.checkLimit(len(differ)); err != nil {
		return scope, err
	}
	for path := range candidates {
		scope.candidates = append(scope.candidates, path)
	}
	sort.Strings(scope.candidates)
	return scope, nil
}

func (r *restoreReview) sourceOpts() gitexec.Opts {
	opts := hermeticOpts(0)
	opts.IndexFile = filepath.Join(r.scratch, "source.index")
	return opts
}

func (r *restoreReview) appendReplaced(top, prefix, blocker string) error {
	before, err := readOperationContent(top, blocker)
	if err != nil {
		return err
	}
	rel, err := filepath.Rel(prefix, blocker)
	if err != nil {
		return err
	}
	r.replaced = blocker
	r.appendFile(RestoreFile{Path: filepath.ToSlash(rel), Before: before})
	return nil
}

// appendUnstaged lists the index entry of a replaced file that the selection
// does not name; an index holds no file above another.
func (r *restoreReview) appendUnstaged(ctx context.Context, top, prefix, blocker string, scope restoreScope) error {
	blocker = filepath.ToSlash(blocker)
	if blocker == r.unstaged || slices.Contains(scope.candidates, blocker) {
		return nil
	}
	r.unstaged = blocker
	entries, err := readIndexFiles(ctx, top, hermeticOpts(0), []string{blocker})
	if err != nil {
		return err
	}
	before, err := readOperationBlob(ctx, top, entries[operationIndexKey{path: blocker}])
	if err != nil || !before.Exists {
		return err
	}
	rel, err := filepath.Rel(prefix, filepath.FromSlash(blocker))
	if err != nil {
		return err
	}
	r.appendFile(RestoreFile{Path: filepath.ToSlash(rel), IndexOnly: true, Before: before})
	return nil
}

func (r *restoreReview) appendFile(file RestoreFile) {
	size := int64(len(file.Before.Bytes) + len(file.After.Bytes))
	if size > sourceblob.MaxRevisionContentBytes-r.previewBytes {
		file.Before.Bytes, file.After.Bytes = nil, nil
	} else {
		r.previewBytes += size
	}
	r.files = append(r.files, file)
}

// attributesTree names a tree whose attributes files are those Git reads when it
// writes paths: the one on disk where there is one, and otherwise the stored
// one. It is "" when the files on disk are all there are.
func (r *restoreReview) attributesTree(effect gitstate.Effect, top string, paths []string) (string, error) {
	onDisk, onlyStored := map[string]string{}, false
	for _, path := range paths {
		for parent := filepath.Dir(path); ; parent = filepath.Dir(parent) {
			name := filepath.ToSlash(filepath.Join(parent, ".gitattributes"))
			if _, seen := onDisk[name]; !seen {
				place := filepath.Join(top, name)
				if err := r.captureInput(place); err != nil {
					return "", err
				}
				onDisk[name] = ""
				if input := r.inputs[place]; input.Exists && input.Mode.IsRegular() {
					onDisk[name] = place
				} else if stored, err := readRestoreTreeEntry(effect, top, r.indexTree, name); err != nil {
					return "", err
				} else if stored.exists {
					onlyStored = true
				}
			}
			if parent == "." {
				break
			}
		}
	}
	if !onlyStored {
		return "", nil
	}
	opts := hermeticOpts(0)
	opts.IndexFile = filepath.Join(r.scratch, "attributes.index")
	if _, err := changeGit(effect, top, opts, "read-tree", r.indexTree); err != nil {
		return "", err
	}
	for name, place := range onDisk {
		if place == "" {
			continue
		}
		object, err := changeGit(effect, top, opts, "hash-object", "-w", "--no-filters", "--", place)
		if err != nil {
			return "", err
		}
		if _, err := changeGit(effect, top, opts, "update-index", "--add", "--cacheinfo", "100644,"+strings.TrimSpace(string(object))+","+name); err != nil {
			return "", err
		}
	}
	tree, err := changeGit(effect, top, opts, "write-tree")
	return strings.TrimSpace(string(tree)), err
}

// restoredContents reads what Git will write for each candidate from its
// objects, with the conversions of a checkout. Nothing takes the files' names
// before the review.
func (r *restoreReview) restoredContents(effect gitstate.Effect, top string, scope restoreScope) (map[string]RestoreContent, error) {
	var stored []string
	for _, path := range scope.candidates {
		if scope.stored[path] && !r.stored[operationIndexKey{path: path}].mode.IsDir() {
			stored = append(stored, path)
		}
	}
	if len(stored) == 0 {
		return nil, nil
	}
	attributes, err := r.attributesTree(effect, top, stored)
	if err != nil {
		return nil, err
	}
	if err := checkLFSContent(effect, top, r.sourceOpts(), stored); err != nil {
		return nil, err
	}
	entries, err := readIndexFiles(effect, top, r.sourceOpts(), stored)
	if err != nil {
		return nil, err
	}
	opts := hermeticOpts(0)
	if attributes != "" {
		opts.ExtraConfig = append(opts.ExtraConfig, "attr.tree="+attributes)
	}
	links, err := restoreGit(effect, top, hermeticOpts(0), "config", "--type=bool", "--default=true", "core.symlinks")
	if err != nil {
		return nil, err
	}
	contents := make(map[string]RestoreContent, len(stored))
	for _, path := range stored {
		found := entries[operationIndexKey{path: path}]
		if found.mode.IsDir() {
			return nil, operationRefusal(RefusedSubmoduleChangeUnsupported, path)
		}
		entry := restoreTreeEntry{exists: true, object: found.oid, mode: found.mode}
		conversion := []string{"--filters", "--path=" + path}
		if entry.mode&os.ModeSymlink != 0 {
			conversion = []string{"blob"}
			if strings.TrimSpace(string(links)) == "false" {
				entry.mode = 0o644
			}
		}
		if contents[path], err = readRestoreObject(effect, top, opts, entry, conversion...); err != nil {
			return nil, err
		}
	}
	return contents, nil
}

// readWorktree reads one worktree file. A folder that the restore replaces
// counts as no file; its own files are listed apart.
func (r *restoreReview) readWorktree(root, path, repositoryPath string) (RestoreContent, string, error) {
	if _, replaced := r.folders[repositoryPath]; replaced && folderAt(root, path) {
		return RestoreContent{}, "", nil
	}
	return readRestoreWorktree(root, path)
}

// readRestoreWorktree reads the file Git would find at path. Git does not
// follow a linked parent folder, so nothing exists below one, or below a file;
// blocker names it.
func readRestoreWorktree(root, path string) (content RestoreContent, blocker string, err error) {
	blocker, err = fspath.FolderBlocker(root, path)
	if err != nil || blocker != "" {
		return RestoreContent{}, blocker, err
	}
	content, err = readOperationContent(root, filepath.FromSlash(path))
	return content, "", err
}

func readRestoreContent(path string) (RestoreContent, error) {
	info, err := os.Lstat(path)
	if os.IsNotExist(err) || errors.Is(err, syscall.ENOTDIR) {
		return RestoreContent{}, nil
	}
	if err != nil {
		return RestoreContent{}, err
	}
	content := RestoreContent{Exists: true, Mode: gitFileMode(info.Mode())}
	var reader io.Reader
	switch {
	case info.Mode()&os.ModeSymlink != 0:
		link, err := os.Readlink(path)
		if err != nil {
			return RestoreContent{}, err
		}
		reader = strings.NewReader(link)
	case info.Mode().IsRegular():
		file, err := gitrepo.File(path).Open()
		if err != nil {
			return RestoreContent{}, err
		}
		defer func() { _ = file.Close() }()
		reader = file
	default:
		return RestoreContent{}, fmt.Errorf("restore target is not a regular file or symlink: %s", path)
	}
	return readRestoreStream(content, reader)
}

func readRestoreStream(content RestoreContent, reader io.Reader) (RestoreContent, error) {
	hash := sha256.New()
	limited := io.LimitReader(io.TeeReader(reader, hash), sourceblob.MaxRevisionContentBytes+1)
	raw, err := io.ReadAll(limited)
	if err != nil {
		return RestoreContent{}, err
	}
	content.Size = int64(len(raw))
	if content.Size <= sourceblob.MaxRevisionContentBytes {
		content.Bytes = raw
	} else {
		n, err := io.Copy(hash, reader)
		if err != nil {
			return RestoreContent{}, err
		}
		content.Size += n
	}
	content.SHA256 = hex.EncodeToString(hash.Sum(nil))
	return content, nil
}

func (r *restoreReview) validate(ctx context.Context, dir string) error {
	for path, expected := range r.inputs {
		current, err := readRestoreInput(path)
		if err != nil {
			return err
		}
		if current.Exists != expected.Exists || current.SHA256 != expected.SHA256 {
			return operationRefusal(RefusedRepositoryChanged, path)
		}
	}
	tree, err := r.readIndexTree(ctx, dir)
	if err != nil {
		return err
	}
	if tree != r.indexTree {
		return operationRefusal(RefusedRepositoryChanged)
	}
	for _, file := range r.files {
		if file.IndexOnly {
			continue
		}
		current, blocker, err := r.readWorktree(dir, file.Path, filepath.ToSlash(filepath.Join(r.prefix, file.Path)))
		if err != nil {
			return err
		}
		if blocker != file.Blocker || current.Exists != file.Before.Exists || current.Mode != file.Before.Mode || current.SHA256 != file.Before.SHA256 {
			return operationRefusal(RefusedRepositoryChanged, file.Path)
		}
	}
	return r.validateFolders()
}

func (r *restoreReview) captureInput(path string) error {
	if _, exists := r.inputs[path]; exists {
		return nil
	}
	content, err := readRestoreInput(path)
	if err != nil {
		return err
	}
	content.Bytes = nil
	r.inputs[path] = content
	return nil
}

// readRestoreInput reads a file that decides how Git converts content, without
// the marker Git LFS adds to the configuration when the review first uses it.
func readRestoreInput(path string) (RestoreContent, error) {
	content, err := readRestoreContent(path)
	if err != nil || content.Bytes == nil {
		return content, err
	}
	sum := sha256.Sum256(lfsVersionMarker.ReplaceAll(content.Bytes, nil))
	content.SHA256 = hex.EncodeToString(sum[:])
	return content, nil
}
