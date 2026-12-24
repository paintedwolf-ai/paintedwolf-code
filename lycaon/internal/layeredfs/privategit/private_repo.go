package privategit

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/gitexec"
)

// openedRepo reads one private repository through its opened folder. A worker can write such a
// repository, so it is only a source of refs, index entries and objects: no link is followed, and
// its settings, hooks, attributes, alternates and replacement refs are never consulted.
type openedRepo struct {
	base string
	path string
	root *os.Root
}

// openPrivateRepo opens gitDir below base one folder at a time. Only base itself is out of a worker's
// reach.
func openPrivateRepo(base, gitDir string) (*openedRepo, error) {
	rel, err := filepath.Rel(base, gitDir)
	if err != nil {
		return nil, err
	}
	if !filepath.IsLocal(rel) || rel == "." {
		return nil, ErrUnauthorizedGitTarget
	}
	root, err := os.OpenRoot(base)
	if err != nil {
		return nil, err
	}
	for name := range strings.SplitSeq(filepath.ToSlash(rel), "/") {
		next, err := openFolderIn(root, name)
		_ = root.Close()
		if err != nil {
			return nil, err
		}
		root = next
	}
	return &openedRepo{base: base, path: gitDir, root: root}, nil
}

// openViewRepo opens one of view's repositories below the folder that holds it.
func openViewRepo(m *Manager, view *managedView, gitDir string) (*openedRepo, error) {
	bases := []string{viewDirUnder(m.cfg.BackingDir, view.viewID), viewDirUnder(m.canonBackingDir, view.viewID), view.worktreeDir, view.canonWorktreeDir}
	for _, base := range bases {
		if base == "" {
			continue
		}
		if rel, err := filepath.Rel(base, gitDir); err == nil && filepath.IsLocal(rel) {
			return openPrivateRepo(base, gitDir)
		}
	}
	return nil, ErrUnauthorizedGitTarget
}

func openFolderIn(parent *os.Root, name string) (*os.Root, error) {
	info, err := parent.Lstat(name)
	if err != nil {
		return nil, err
	}
	if !info.IsDir() {
		return nil, ErrUnauthorizedGitTarget
	}
	folder, err := parent.OpenRoot(name)
	if err != nil {
		return nil, err
	}
	opened, err := folder.Stat(".")
	if err == nil && !os.SameFile(info, opened) {
		err = ErrUnauthorizedGitTarget
	}
	if err != nil {
		_ = folder.Close()
		return nil, err
	}
	return folder, nil
}

// capturedTips reads a repository the host staged below base.
func capturedTips(ctx context.Context, store *RetainedObjectStore, base, gitDir string) ([]string, map[string]string, error) {
	opened, err := openPrivateRepo(base, gitDir)
	if err != nil {
		return nil, nil, err
	}
	defer opened.close()
	return opened.tips(ctx, store)
}

// seedAlternates lists the stores a seeded repository borrows from. The host wrote it, and no worker
// has had it yet.
func seedAlternates(gitDir string) ([]string, error) {
	raw, err := readBoundedRegularFromDir(filepath.Join(gitDir, "objects", "info"), "alternates", maxGitMetadataBytes)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var dirs []string
	for line := range strings.Lines(string(raw)) {
		if dir := strings.TrimSpace(line); filepath.IsAbs(dir) {
			dirs = append(dirs, dir)
		}
	}
	return dirs, nil
}

func (r *openedRepo) close() { _ = r.root.Close() }

// unchanged reports an error when another folder took the repository's place since it was opened.
func (r *openedRepo) unchanged() error {
	now, err := openPrivateRepo(r.base, r.path)
	if err != nil {
		return err
	}
	defer now.close()
	current, err := now.root.Stat(".")
	if err != nil {
		return err
	}
	opened, err := r.root.Stat(".")
	if err != nil {
		return err
	}
	if !os.SameFile(current, opened) {
		return ErrUnauthorizedGitTarget
	}
	return nil
}

// tips lists every object the repository's refs, HEAD and index name, and its refs by name.
func (r *openedRepo) tips(ctx context.Context, store *RetainedObjectStore) ([]string, map[string]string, error) {
	refs, err := r.refs()
	if err != nil {
		return nil, nil, err
	}
	var oids []string
	seen := make(map[string]struct{}, len(refs))
	add := func(oid string) {
		if _, ok := seen[oid]; !ok {
			seen[oid] = struct{}{}
			oids = append(oids, oid)
		}
	}
	for _, oid := range refs {
		add(oid)
	}
	raw, _, err := readBoundedRegularFromRoot(r.root, "HEAD", maxGitPointerBytes)
	if err != nil {
		return nil, nil, err
	}
	head := strings.TrimSpace(string(raw))
	target, symbolic := strings.CutPrefix(head, "ref:")
	switch {
	case symbolic:
		if oid, ok := refs[strings.TrimSpace(target)]; ok {
			add(oid)
		}
	case len(head) == 40 && isHexString(head):
		add(strings.ToLower(head))
	default:
		return nil, nil, fmt.Errorf("%w: invalid HEAD %q", ErrCorruptObjectStore, head)
	}
	staged, err := r.indexOIDs(ctx, store)
	if err != nil {
		return nil, nil, err
	}
	for _, oid := range staged {
		add(oid)
	}
	slices.Sort(oids)
	return oids, refs, nil
}

func (r *openedRepo) refs() (map[string]string, error) {
	refs := make(map[string]string)
	packed, _, err := readBoundedRegularFromRoot(r.root, "packed-refs", maxGitMetadataBytes)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	for line := range strings.Lines(string(packed)) {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, "^") {
			continue
		}
		if fields := strings.Fields(line); len(fields) >= 2 && len(fields[0]) == 40 && isHexString(fields[0]) {
			refs[fields[1]] = strings.ToLower(fields[0])
		}
	}
	return refs, r.looseRefs("refs", refs)
}

func (r *openedRepo) looseRefs(dir string, refs map[string]string) error {
	if err := confineRootPath(r.root, dir, ErrUnauthorizedGitTarget); err != nil {
		return err
	}
	info, err := r.root.Lstat(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return fmt.Errorf("%w: ref folder %s", ErrUnauthorizedGitTarget, dir)
	}
	entries, err := fs.ReadDir(r.root.FS(), dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	for _, entry := range entries {
		name := path.Join(dir, entry.Name())
		if entry.IsDir() {
			if err := r.looseRefs(name, refs); err != nil {
				return err
			}
			continue
		}
		if strings.HasSuffix(name, ".lock") {
			continue
		}
		raw, _, err := readBoundedRegularFromRoot(r.root, filepath.FromSlash(name), maxGitPointerBytes)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		switch value := strings.TrimSpace(string(raw)); {
		case len(value) == 40 && isHexString(value):
			refs[name] = strings.ToLower(value)
		case !strings.HasPrefix(value, "ref:"):
			return fmt.Errorf("%w: invalid ref %s", ErrCorruptObjectStore, name)
		}
	}
	return nil
}

// indexOIDs lists the staged objects. Git reads a copy of the index in a repository of our own.
func (r *openedRepo) indexOIDs(ctx context.Context, store *RetainedObjectStore) ([]string, error) {
	index, _, err := readBoundedRegularFromRoot(r.root, "index", maxGitIndexBytes)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	check, err := newCheckRepo(store.ObjectsDir())
	if err != nil {
		return nil, err
	}
	defer check.close()
	if err := os.WriteFile(filepath.Join(check.dir, "index"), index, 0o600); err != nil {
		return nil, err
	}
	shared, err := SharedIndexNames(r.root.FS())
	if err != nil {
		return nil, err
	}
	for _, name := range shared {
		raw, _, err := readBoundedRegularFromRoot(r.root, name, maxGitIndexBytes)
		if err != nil {
			return nil, err
		}
		if err := os.WriteFile(filepath.Join(check.dir, name), raw, 0o600); err != nil {
			return nil, err
		}
	}
	sink := &lsFilesStageSink{seen: make(map[string]struct{})}
	if err := check.run(ctx, []string{"ls-files", "--stage"}, gitexec.Opts{}, sink); err != nil {
		return nil, fmt.Errorf("%w: invalid git index: %w", ErrCorruptObjectStore, err)
	}
	sink.flush()
	return sink.oids, nil
}

// retain copies the repository's objects into the store and returns what tips reach there. borrowed
// names further stores the host itself gave the repository; its own alternates are not read.
func (r *openedRepo) retain(ctx context.Context, store *RetainedObjectStore, tips []string, borrowed ...string) (InitMetrics, []string, error) {
	sources := []objectSource{{workerWritten: true, open: func() (*os.Root, bool, error) {
		objects, err := openFolderIn(r.root, "objects")
		return objects, err == nil, err
	}}}
	for _, dir := range borrowed {
		sources = append(sources, objectSource{open: func() (*os.Root, bool, error) { return openHostObjectRoot(dir) }})
	}
	metrics, reachable, err := importObjects(ctx, store, sources, tips)
	if err != nil {
		return metrics, nil, fmt.Errorf("objects of %s: %w", r.path, err)
	}
	return metrics, reachable, r.unchanged()
}
