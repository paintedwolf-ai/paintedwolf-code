package privategit

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/gitexec"
	"github.com/lycaon/lycaon/internal/gitrepo"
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
	root, err := openFolderBelow(base, filepath.ToSlash(rel))
	if err != nil {
		return nil, err
	}
	return &openedRepo{base: base, path: gitDir, root: root}, nil
}

// openFolderBelow opens rel below base one folder at a time, following no link.
func openFolderBelow(base, rel string) (*os.Root, error) {
	folder, err := os.OpenRoot(base)
	if err != nil || rel == "." {
		return folder, err
	}
	for name := range strings.SplitSeq(rel, "/") {
		next, err := openFolderIn(folder, name)
		_ = folder.Close()
		if err != nil {
			return nil, err
		}
		folder = next
	}
	return folder, nil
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
	if info.Mode()&fs.ModeSymlink != 0 {
		return nil, errNotFollowed
	}
	if !info.IsDir() {
		return nil, ErrUnauthorizedGitTarget
	}
	folder, err := parent.OpenRoot(fspath.DirectoryRootPath(name))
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

// ReattachInstalledRepo keeps in this store what a repository from an earlier process names, and makes
// the store the one the repository borrows from. hostObjects are further stores its objects may lie in.
func (m *Manager) ReattachInstalledRepo(ctx context.Context, base, gitDir string, at MaterializedRepoAt, hostObjects ...string) error {
	opened, err := openPrivateRepo(base, gitDir)
	if err != nil {
		return err
	}
	defer opened.close()
	tips, _, err := opened.tips(ctx, m.store.ObjectsDir())
	if err != nil {
		return err
	}
	if at.InitialHead != "" {
		tips = append(tips, at.InitialHead)
	}
	for _, oid := range at.InitialRefs {
		tips = append(tips, oid)
	}
	if _, _, err := opened.retain(ctx, m.store, retainRequest{tips: tips, stores: hostObjects}); err != nil {
		return err
	}
	return opened.borrowFrom(m.store.ObjectsDir())
}

// borrowFrom writes the repository's alternates.
func (r *openedRepo) borrowFrom(objectDirs ...string) error {
	objects, err := openFolderIn(r.root, "objects")
	if err != nil {
		return err
	}
	defer func() { _ = objects.Close() }()
	if err := objects.Mkdir("info", 0o700); err != nil && !errors.Is(err, fs.ErrExist) {
		return err
	}
	info, err := openFolderIn(objects, "info")
	if err != nil {
		return err
	}
	defer func() { _ = info.Close() }()
	want := strings.Join(objectDirs, "\n") + "\n"
	switch raw, _, err := readBoundedRegularFromRoot(info, "alternates", maxGitMetadataBytes); {
	case err == nil && string(raw) == want:
		return nil
	case err != nil && !errors.Is(err, fs.ErrNotExist):
		return err
	}
	const next = "alternates.next"
	if err := info.RemoveAll(next); err != nil {
		return err
	}
	file, err := info.OpenFile(next, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		return err
	}
	_, err = file.WriteString(want)
	if err := errors.Join(err, file.Sync(), file.Close()); err != nil {
		return err
	}
	return info.Rename(next, "alternates")
}

// repoStartState is what a repository starts from: its refs, and the tips to keep for it.
type repoStartState struct {
	refs map[string]string
	tips []string
}

// capturedObjects reads a repository the host staged below base. A mounted view leaves the project's refs
// to the project, so only HEAD and the index are to be kept.
func capturedObjects(ctx context.Context, mgr *Manager, view *managedView, base, gitDir string) (repoStartState, error) {
	opened, err := openPrivateRepo(base, gitDir)
	if err != nil {
		return repoStartState{}, err
	}
	defer opened.close()
	named, err := opened.namedObjects()
	if err != nil {
		return repoStartState{}, err
	}
	refs := named.refs
	if !view.materialized {
		named = named.beyond(refs)
	}
	tips, err := named.tips(ctx, mgr.store.ObjectsDir())
	return repoStartState{refs: refs, tips: tips}, err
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

// namedObjects is what a repository's files say about its objects. Reading it starts no process, because
// writes may be held meanwhile.
type namedObjects struct {
	refs    map[string]string
	head    repoHead
	stashes []string
	index   map[string][]byte // The index and what it is split into, by file name.
}

func (r *openedRepo) namedObjects() (named namedObjects, err error) {
	if named.refs, err = r.refs(); err == nil {
		if named.head, err = r.head(); err == nil {
			named.index, err = r.indexFiles()
		}
	}
	return named, because(CauseRepositoryUnreadable, err)
}

// tips lists every object that the refs, HEAD and the index name. Git reads the index.
func (n namedObjects) tips(ctx context.Context, objectsDir string) ([]string, error) {
	oids := append(slices.Collect(maps.Values(n.refs)), n.stashes...)
	if n.head.oid != "" {
		oids = append(oids, n.head.oid)
	}
	staged, err := indexOIDs(ctx, objectsDir, n.index)
	if err != nil {
		return nil, err
	}
	oids = append(oids, staged...)
	slices.Sort(oids)
	return slices.Compact(oids), nil
}

// tips lists every object the repository's refs, HEAD and index name, and its refs by name.
func (r *openedRepo) tips(ctx context.Context, objectsDir string) ([]string, map[string]string, error) {
	named, err := r.namedObjects()
	if err != nil {
		return nil, nil, err
	}
	oids, err := named.tips(ctx, objectsDir)
	return oids, named.refs, err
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
	folder, err := openFolderIn(r.root, "refs")
	if errors.Is(err, fs.ErrNotExist) {
		return refs, nil
	}
	if err != nil {
		return nil, err
	}
	defer func() { _ = folder.Close() }()
	budget := &entryBudget{of: EntriesRefs, limit: maxLooseRefEntries}
	return refs, looseRefs(folder, "refs", 0, budget, refs)
}

func looseRefs(folder *os.Root, prefix string, depth int, budget *entryBudget, refs map[string]string) error {
	if depth > maxRefNameParts {
		return &TooManyEntriesError{Kind: EntriesRefNameParts, Limit: maxRefNameParts}
	}
	entries, err := budget.list(folder)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		name := path.Join(prefix, entry.Name())
		if entry.IsDir() {
			inner, err := openFolderIn(folder, entry.Name())
			if err != nil {
				return err
			}
			err = looseRefs(inner, name, depth+1, budget, refs)
			_ = inner.Close()
			if err != nil {
				return err
			}
			continue
		}
		if strings.HasSuffix(name, ".lock") {
			continue
		}
		raw, _, err := readBoundedRegularFromRoot(folder, entry.Name(), gitrepo.MaxRefBytes)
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

func (r *openedRepo) indexFiles() (map[string][]byte, error) {
	index, _, err := readBoundedRegularFromRoot(r.root, "index", maxGitIndexBytes)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	files := map[string][]byte{"index": index}
	shared, err := SharedIndexNames(r.root.FS())
	if err != nil {
		return nil, err
	}
	for _, name := range shared {
		if files[name], _, err = readBoundedRegularFromRoot(r.root, name, maxGitIndexBytes); err != nil {
			return nil, err
		}
	}
	return files, nil
}

// indexOIDs lists the staged objects. Git reads the copied index in a repository of our own.
func indexOIDs(ctx context.Context, objectsDir string, files map[string][]byte) ([]string, error) {
	if len(files) == 0 {
		return nil, nil
	}
	check, err := newCheckRepo(objectsDir)
	if err != nil {
		return nil, err
	}
	defer check.close()
	for name, raw := range files {
		if err := check.addFile(name, raw); err != nil {
			return nil, err
		}
	}
	sink := &lsFilesStageSink{seen: make(map[string]struct{})}
	if err := check.run(ctx, []string{"ls-files", "--sparse", "--stage"}, gitexec.Opts{}, sink); err != nil {
		return nil, fmt.Errorf("%w: invalid git index: %w", ErrCorruptObjectStore, err)
	}
	sink.flush()
	return sink.oids, nil
}

// readIndexEntries parses every staged entry of files using Git in an isolated check repository.
func readIndexEntries(ctx context.Context, objectsDir string, files map[string][]byte) ([]IndexEntry, error) {
	if len(files) == 0 {
		return nil, nil
	}
	check, err := newCheckRepo(objectsDir)
	if err != nil {
		return nil, err
	}
	defer check.close()
	for name, raw := range files {
		if err := check.addFile(name, raw); err != nil {
			return nil, err
		}
	}
	var out bytes.Buffer
	if err := check.run(ctx, []string{"ls-files", "--sparse", "--stage", "-z"}, gitexec.Opts{}, &out); err != nil {
		return nil, fmt.Errorf("%w: invalid git index: %w", ErrCorruptObjectStore, err)
	}
	var entries []IndexEntry
	for _, rec := range bytes.Split(out.Bytes(), []byte{0}) {
		if len(rec) == 0 {
			continue
		}
		meta, filePath, ok := bytes.Cut(rec, []byte{'\t'})
		if !ok {
			return nil, fmt.Errorf("%w: malformed git index entry", ErrCorruptObjectStore)
		}
		fields := strings.Fields(string(meta))
		if len(fields) < 3 || len(fields[1]) != 40 || !isHexString(fields[1]) {
			return nil, fmt.Errorf("%w: malformed git index metadata", ErrCorruptObjectStore)
		}
		stage := 0
		switch fields[2] {
		case "0":
			stage = 0
		case "1":
			stage = 1
		case "2":
			stage = 2
		case "3":
			stage = 3
		default:
			return nil, fmt.Errorf("%w: invalid git index stage %q", ErrCorruptObjectStore, fields[2])
		}
		entries = append(entries, IndexEntry{
			Mode:  fields[0],
			OID:   strings.ToLower(fields[1]),
			Stage: stage,
			Path:  string(filePath),
		})
	}
	return entries, nil
}

// retainRequest names what to keep of a repository.
type retainRequest struct {
	tips []string
	// beyond are commits whose history the store already keeps.
	beyond []string
	// stores are further stores the host itself gave the repository, which are copied.
	stores []string
	// project are the folders it borrows from, of which only what tips reach is copied.
	project []authorizedObjectDir
	// leaseID gets what is kept, and everything that it retains is given back.
	leaseID string
}

func (want retainRequest) importedTips() importedTips {
	return importedTips{tips: want.tips, beyond: want.beyond, project: presentObjectDirs(want.project), leaseID: want.leaseID}
}

// retain copies the repository's objects into the store and returns what the tips reach there. The
// repository's own alternates are not read.
func (r *openedRepo) retain(ctx context.Context, store *RetainedObjectStore, want retainRequest) (InitMetrics, []string, error) {
	sources := []objectSource{{workerWritten: true, open: func() (*os.Root, bool, error) {
		objects, err := openFolderIn(r.root, "objects")
		return objects, err == nil, err
	}}}
	for _, dir := range want.stores {
		sources = append(sources, objectSource{open: func() (*os.Root, bool, error) { return openHostObjectRoot(dir) }})
	}
	metrics, reachable, err := importObjects(ctx, store, sources, want.importedTips())
	if err != nil {
		return InitMetrics{}, nil, fmt.Errorf("objects of %s: %w", r.path, err)
	}
	return metrics, reachable, because(CauseRepositoryUnreadable, r.unchanged())
}
