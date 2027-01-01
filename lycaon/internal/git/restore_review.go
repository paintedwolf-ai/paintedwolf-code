package git

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/lycaon/lycaon/internal/gitexec"
	"github.com/lycaon/lycaon/internal/gitlease"
	"github.com/lycaon/lycaon/internal/gitrepo"
	"github.com/lycaon/lycaon/internal/gitstate"
	"github.com/lycaon/lycaon/internal/sourceblob"
)

// RestorePathLimitError reports that a restore operation resolved to more
// distinct Git target paths than the per-call bound permits.
type RestorePathLimitError struct {
	Count int
	Max   int
}

func (e *RestorePathLimitError) Error() string {
	return fmt.Sprintf("git restore resolved %d distinct targets; the maximum is %d", e.Count, e.Max)
}

// RestoreFile describes one exact file Git will restore, including index-only changes.
type RestoreFile struct {
	Path          string
	IndexOnly     bool
	IndexStage    int
	Before, After RestoreContent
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
	// replacedLink is the last linked folder listed; files are visited in order.
	replacedLink string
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

func prepareRestoreReview(ctx context.Context, dir, source string, staged, worktree bool, paths []string) (*restoreReview, error) {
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
	r := &restoreReview{scratch: scratch, close: remove, inputs: make(map[string]RestoreContent)}
	if r.indexTree, err = r.readIndexTree(ctx, dir); err != nil {
		r.close()
		return nil, err
	}
	if source == "" {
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
	if err := r.prepareFiles(ctx, dir, staged, worktree, paths); err != nil {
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

func checkRestoreTargetLimit(ctx context.Context, dir, source string, paths []string) (string, error) {
	scratch, remove, err := gitexec.MakeScratch(ctx, "restore-limit-*")
	if err != nil {
		return "", err
	}
	r := &restoreReview{scratch: scratch, close: remove}
	defer r.close()
	indexSHA, err := r.readIndexTree(ctx, dir)
	if err != nil {
		return "", err
	}
	r.indexTree = indexSHA
	explicitSource := source != ""
	resolvedSource := source
	if resolvedSource == "" {
		resolvedSource = indexSHA
	}
	frozen, err := restoreGit(ctx, dir, hermeticOpts(0), "rev-parse", "--verify", "--end-of-options", resolvedSource+"^{tree}")
	if err != nil {
		return "", err
	}
	frozenSHA := strings.TrimSpace(string(frozen))
	r.source = frozenSHA
	_, _, ordered, _, err := r.resolveTargets(ctx, dir, paths)
	if err != nil {
		return "", err
	}
	if len(ordered) > DefaultGitRestoreMaxPaths {
		return "", &RestorePathLimitError{Count: len(ordered), Max: DefaultGitRestoreMaxPaths}
	}
	if explicitSource {
		return frozenSHA, nil
	}
	return "", nil
}

func (r *restoreReview) resolveTargets(ctx context.Context, dir string, paths []string) (top, prefix string, ordered, sourcePaths []string, err error) {
	top, ok, _ := probeToplevel(ctx, dir)
	if !ok {
		return "", "", nil, nil, fmt.Errorf("restore repository root is unavailable")
	}
	canonicalDir, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return "", "", nil, nil, err
	}
	prefix, err = filepath.Rel(top, canonicalDir)
	if err != nil {
		return "", "", nil, nil, err
	}
	selected := make([]string, 0, len(paths))
	for _, path := range paths {
		selected = append(selected, filepath.ToSlash(filepath.Join(prefix, path)))
	}
	rehearsal := gitstate.Rehearse(ctx)
	beforePaths, err := r.listTreePaths(rehearsal, top, "before", r.indexTree, selected)
	if err != nil {
		return "", "", nil, nil, err
	}
	afterPaths := beforePaths
	if r.source != r.indexTree {
		afterPaths, err = r.listTreePaths(rehearsal, top, "after", r.source, selected)
		if err != nil {
			return "", "", nil, nil, err
		}
	}
	all := make(map[string]bool, len(beforePaths)+len(afterPaths))
	for _, path := range beforePaths {
		all[path] = true
	}
	for _, path := range afterPaths {
		all[path] = true
	}
	ordered = make([]string, 0, len(all))
	for path := range all {
		ordered = append(ordered, path)
	}
	sort.Strings(ordered)
	return top, prefix, ordered, afterPaths, nil
}

func (r *restoreReview) prepareFiles(ctx context.Context, dir string, staged, worktree bool, paths []string) error {
	top, prefix, ordered, sourcePaths, err := r.resolveTargets(ctx, dir, paths)
	if err != nil {
		return err
	}
	if len(ordered) > DefaultGitRestoreMaxPaths {
		return &RestorePathLimitError{Count: len(ordered), Max: DefaultGitRestoreMaxPaths}
	}
	var restored map[string]RestoreContent
	if worktree {
		restored, err = r.restoredContents(gitstate.Rehearse(ctx), top, sourcePaths)
		if err != nil {
			return err
		}
	}
	for _, path := range ordered {
		rel, err := filepath.Rel(prefix, filepath.FromSlash(path))
		if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return fmt.Errorf("restore target is outside the project")
		}
		if worktree {
			before, link, err := readRestoreWorktree(top, path)
			if err != nil {
				return err
			}
			after := restored[path]
			if link != "" && link != r.replacedLink && after.Exists {
				if err := r.appendReplacedLink(top, prefix, link); err != nil {
					return err
				}
			}
			r.appendFile(RestoreFile{Path: filepath.ToSlash(rel), Before: before, After: after})
		}
		if staged {
			before, err := readRestoreTreeFile(ctx, top, r.indexTree, path)
			if err != nil {
				return err
			}
			after, err := readRestoreTreeFile(ctx, top, r.source, path)
			if err != nil {
				return err
			}
			r.appendFile(RestoreFile{Path: filepath.ToSlash(rel), IndexOnly: true, Before: before, After: after})
		}
	}
	return nil
}

// appendReplacedLink records a linked parent folder that Git removes to write
// the files below it.
func (r *restoreReview) appendReplacedLink(top, prefix, link string) error {
	before, err := readOperationContent(top, link)
	if err != nil {
		return err
	}
	rel, err := filepath.Rel(prefix, link)
	if err != nil {
		return err
	}
	r.replacedLink = link
	r.appendFile(RestoreFile{Path: filepath.ToSlash(rel), Before: before})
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

func (r *restoreReview) listTreePaths(effect gitstate.Effect, top, label, tree string, paths []string) ([]string, error) {
	opts := hermeticOpts(0)
	opts.IndexFile = filepath.Join(r.scratch, label+".index")
	if _, err := changeGit(effect, top, opts, "read-tree", tree); err != nil {
		return nil, err
	}
	args := append([]string{"--literal-pathspecs", "ls-files", "-z", "--"}, paths...)
	var selected []string
	if err := gitexec.RunRecords(effect, top, args, opts, func(path []byte) error {
		selected = append(selected, string(path))
		return nil
	}); err != nil {
		return nil, err
	}
	return selected, nil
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

// restoredContents reads what Git will write at paths from its objects, with the
// conversions of a checkout. Nothing takes the files' names before the review.
func (r *restoreReview) restoredContents(effect gitstate.Effect, top string, paths []string) (map[string]RestoreContent, error) {
	attributes, err := r.attributesTree(effect, top, paths)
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
	contents := make(map[string]RestoreContent, len(paths))
	for _, path := range paths {
		entry, err := readRestoreTreeEntry(effect, top, r.source, path)
		if err != nil {
			return nil, err
		}
		if !entry.exists {
			continue
		}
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

// readRestoreWorktree reads the file Git would find at path. Git does not
// follow a linked parent folder, so nothing exists below one; link names it.
func readRestoreWorktree(root, path string) (content RestoreContent, link string, err error) {
	path = filepath.FromSlash(path)
	for i, char := range path {
		if char != filepath.Separator {
			continue
		}
		info, err := os.Lstat(filepath.Join(root, path[:i]))
		if os.IsNotExist(err) {
			return RestoreContent{}, "", nil
		}
		if err != nil {
			return RestoreContent{}, "", err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return RestoreContent{}, path[:i], nil
		}
	}
	content, err = readOperationContent(root, path)
	return content, "", err
}

func readRestoreContent(path string) (RestoreContent, error) {
	info, err := os.Lstat(path)
	if os.IsNotExist(err) {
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
		current, err := readRestoreContent(path)
		if err != nil {
			return err
		}
		if current.Exists != expected.Exists || current.SHA256 != expected.SHA256 {
			return operationRefusal("repository_changed_during_review", path)
		}
	}
	tree, err := r.readIndexTree(ctx, dir)
	if err != nil {
		return err
	}
	if tree != r.indexTree {
		return operationRefusal("repository_changed_during_review")
	}
	for _, file := range r.files {
		if file.IndexOnly {
			continue
		}
		current, _, err := readRestoreWorktree(dir, file.Path)
		if err != nil {
			return err
		}
		if current.Exists != file.Before.Exists || current.Mode != file.Before.Mode || current.SHA256 != file.Before.SHA256 {
			return operationRefusal("repository_changed_during_review", file.Path)
		}
	}
	return nil
}

func (r *restoreReview) captureInput(path string) error {
	if _, exists := r.inputs[path]; exists {
		return nil
	}
	content, err := readRestoreContent(path)
	if err != nil {
		return err
	}
	content.Bytes = nil
	r.inputs[path] = content
	return nil
}
