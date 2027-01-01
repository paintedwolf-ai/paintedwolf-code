package privategit

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/gitexec"
	"github.com/lycaon/lycaon/internal/gitrepo"
	"github.com/lycaon/lycaon/internal/layeredfs"
)

// A worker can make or clone a repository that the project does not have. Its .git lies among the
// worker's own files, so a checkpoint finds it while it captures those.

// UnsavedReason is why commits of a repository the worker made are in no checkpoint.
type UnsavedReason string

const (
	// UnsavedOutside is a .git file that leads out of the worker's folder. It is not followed.
	UnsavedOutside UnsavedReason = "outside"
	// UnsavedCached names a folder of dependencies, caches or build output with such repositories.
	UnsavedCached UnsavedReason = "cached"
	// UnsavedDetached is a linked worktree whose HEAD is on no branch.
	UnsavedDetached UnsavedReason = "detached"
	// UnsavedUnreadable is a repository that is damaged or lacks objects.
	UnsavedUnreadable UnsavedReason = "unreadable"
)

// MadeRepository is a repository the worker made, as read while the view was held.
type MadeRepository struct {
	Path    layeredfs.QualifiedPath
	Unsaved UnsavedReason
	Head    string
	Refs    map[string]string

	repo  *openedRepo
	tips  []string
	close func()
}

// Close gives up the repository's files.
func (r *MadeRepository) Close() {
	if r.close != nil {
		r.close()
	}
}

// Retain keeps the repository's objects under the checkpoint's lease and lists them. A repository whose
// own content prevents that becomes unsaved, which is no error.
func (r *MadeRepository) Retain(ctx context.Context, m *Manager, checkpointID string) ([]string, error) {
	if r.Unsaved != "" {
		return nil, nil
	}
	reachable, err := r.repo.retain(ctx, m.store, r.tips)
	if err != nil {
		return nil, r.leaveOut(ctx, err)
	}
	_, err = m.store.RetainForCheckpoint(checkpointID, reachable)
	return reachable, err
}

func (r *MadeRepository) leaveOut(ctx context.Context, err error) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if cause := causeOf(err); cause == CauseStoreFailed || cause == CauseCheckNotConfined || cause == CauseCheckTimedOut {
		return err
	}
	r.Unsaved = UnsavedUnreadable
	return nil
}

// MadeSource is what a capture found of the repositories of a view.
type MadeSource struct {
	// Held are the changes of a mounted view below .git.
	Held []layeredfs.ChangeEntry
	// Copied are the .git names in a copied folder.
	Copied []layeredfs.QualifiedPath
	// LeftOut reports a folder whose repositories are only named.
	LeftOut func(rel string) bool
}

// MadeRepositories reads the repositories with commits of their own that the worker made in the view's
// root. A clone without such commits can be cloned again and is not listed. Commits in folders that
// LeftOut reports are only named, by the folder, because caches can hold many large clones. With refsOnly,
// objects are not taken.
func (m *Manager) MadeRepositories(ctx context.Context, viewID string, source MadeSource, refsOnly bool) (_ []*MadeRepository, err error) {
	view := m.viewByID(viewID)
	if view == nil {
		return nil, nil
	}
	established, err := m.establishedRepositories(ctx, view)
	if err != nil {
		return nil, err
	}
	reader := madeReader{m: m, view: view, established: established, source: source, core: m.coreOf(view), held: map[string]layeredfs.ChangeEntry{}, refsOnly: refsOnly}
	var made []*MadeRepository
	defer func() {
		if err != nil {
			for _, repository := range made {
				repository.Close()
			}
		}
	}()
	cached := map[string]bool{}
	for _, rel := range reader.find() {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if folder := leftOutFolder(rel, source.LeftOut); folder != "" && cached[folder] {
			continue
		} else if folder != "" {
			reader.refsOnly = true
			repository, err := reader.read(ctx, rel)
			reader.refsOnly = refsOnly
			if err != nil {
				return made, err
			}
			if repository == nil || repository.Unsaved != "" {
				continue
			}
			repository.Close()
			cached[folder] = true
			made = append(made, &MadeRepository{Path: layeredfs.QualifiedPath{RootID: view.rootID, Rel: folder}, Unsaved: UnsavedCached})
			continue
		}
		repository, err := reader.read(ctx, rel)
		if err != nil {
			return made, err
		}
		if repository != nil {
			made = append(made, repository)
		}
	}
	return made, nil
}

func (m *Manager) coreOf(view *managedView) *layeredfs.Core {
	if view.materialized {
		return nil
	}
	if view.coreViewID != "" {
		if view = m.viewByID(view.coreViewID); view == nil {
			return nil
		}
	}
	return view.core
}

// MadeRepositoryChanged reports whether a repository the worker made has commits that saved does not
// hold, or that no checkpoint can hold while named does not know of it. saved finds the state an earlier
// checkpoint has of the repository in a folder.
func (m *Manager) MadeRepositoryChanged(ctx context.Context, viewID string, source MadeSource, saved func(rel string) (RepositoryState, bool), named func(rel string, reason UnsavedReason) bool) (bool, error) {
	if view := m.viewByID(viewID); view != nil && source.Held == nil {
		if core := m.coreOf(view); core != nil {
			changes, err := core.EnumerateChanges(true)
			if err != nil {
				return false, err
			}
			for _, change := range changes {
				if layeredfs.IsGitMetadataPath(change.Path.Rel) {
					source.Held = append(source.Held, change)
				}
			}
		}
	}
	made, err := m.MadeRepositories(ctx, viewID, source, true)
	if err != nil {
		return false, err
	}
	changed := false
	for _, repository := range made {
		repository.Close()
		if repository.Unsaved != "" {
			changed = changed || !named(repository.Path.Rel, repository.Unsaved)
		} else {
			base, found := saved(repository.Path.Rel)
			now := SavedState(repository.Head, repository.Refs)
			changed = changed || !found || now.Head != base.Head || now.Detached != base.Detached || !maps.Equal(now.Refs, base.Refs)
		}
	}
	return changed, nil
}

// leftOutFolder is the highest folder on the way to rel that leftOut reports.
func leftOutFolder(rel string, leftOut func(string) bool) string {
	if leftOut == nil {
		return ""
	}
	folder := ""
	for name := range strings.SplitSeq(rel, "/") {
		if folder = path.Join(folder, name); leftOut(folder) {
			return folder
		}
	}
	return ""
}

type madeReader struct {
	m           *Manager
	view        *managedView
	established map[string]initializedRepo
	source      MadeSource
	core        *layeredfs.Core // Holds the files of a mounted view.
	held        map[string]layeredfs.ChangeEntry
	refsOnly    bool
}

// find lists the folders with a .git that is none of the view's private repositories.
func (r *madeReader) find() []string {
	found := map[string]bool{}
	add := func(rel string) {
		at := strings.Index("/"+rel+"/", "/.git/")
		if at < 0 {
			return
		}
		folder := strings.TrimSuffix(rel[:at], "/")
		if folder == "" {
			folder = "."
		}
		if _, known := r.established[folder]; !known {
			found[folder] = true
		}
	}
	for _, entry := range r.source.Held {
		if entry.Path.RootID == r.view.rootID && !entry.Deleted && filepath.IsLocal(filepath.FromSlash(entry.Path.Rel)) {
			r.held[entry.Path.Rel] = entry
			add(entry.Path.Rel)
		}
	}
	for _, at := range r.source.Copied {
		if at.RootID == r.view.rootID {
			add(at.Rel)
		}
	}
	return slices.Sorted(maps.Keys(found))
}

// read opens the repository of the folder rel. It is nil when that has no commits of its own.
func (r *madeReader) read(ctx context.Context, rel string) (*MadeRepository, error) {
	made := &MadeRepository{Path: layeredfs.QualifiedPath{RootID: r.view.rootID, Rel: rel}}
	gitDir, pointer, err := r.pointer(path.Join(rel, ".git"))
	if err != nil {
		return made, made.leaveOut(ctx, err)
	}
	linked := false
	if pointer {
		target, inside := r.follow(rel, gitDir)
		if !inside {
			made.Unsaved = UnsavedOutside
			return made, nil
		}
		gitDir = target
		_, below, _ := strings.Cut("/"+gitDir, "/.git/")
		linked = strings.HasPrefix(below, "worktrees/")
	}
	if made.repo, made.close, err = r.open(ctx, gitDir); err != nil {
		return made, made.leaveOut(ctx, err)
	}
	head, err := made.repo.head()
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			made.Close()
			return nil, nil
		}
		return made, r.giveUp(ctx, made, err)
	}
	if linked {
		// The branches of a linked worktree are in the repository it belongs to.
		made.Close()
		made.close = nil
		if head.symbolic != "" {
			return nil, nil
		}
		made.Unsaved = UnsavedDetached
		return made, nil
	}
	refs, err := made.repo.refs()
	if err != nil {
		return made, r.giveUp(ctx, made, err)
	}
	if !ownCommits(head, refs) {
		made.Close()
		return nil, nil
	}
	made.Head, made.Refs = head.symbolic, refs
	if head.symbolic == "" {
		refs["HEAD"] = head.oid
	}
	if r.refsOnly {
		return made, nil
	}
	if err := r.takeObjects(ctx, made.repo, gitDir); err != nil {
		return made, r.giveUp(ctx, made, err)
	}
	if _, made.tips, err = made.repo.checkpointState(ctx, r.m.store.ObjectsDir()); err != nil {
		return made, r.giveUp(ctx, made, err)
	}
	return made, nil
}

func (r *madeReader) giveUp(ctx context.Context, made *MadeRepository, err error) error {
	made.Close()
	made.close = nil
	return made.leaveOut(ctx, err)
}

// ownCommits reports whether a branch, HEAD or the stash names a commit that no remote branch names.
func ownCommits(head repoHead, refs map[string]string) bool {
	remote := map[string]bool{"": true}
	for ref, oid := range refs {
		if strings.HasPrefix(ref, "refs/remotes/") {
			remote[oid] = true
		}
	}
	if !remote[head.oid] {
		return true
	}
	for ref, oid := range refs {
		if (strings.HasPrefix(ref, "refs/heads/") || ref == "refs/stash") && !remote[oid] {
			return true
		}
	}
	return false
}

// pointer reads a .git file. For a .git folder it gives that folder back.
func (r *madeReader) pointer(dotGit string) (string, bool, error) {
	var raw []byte
	if r.core != nil {
		entry, file := r.held[dotGit]
		if !file || entry.Kind == layeredfs.EntryDirectory {
			return dotGit, false, nil
		}
		if entry.Kind != layeredfs.EntryRegular {
			return "", false, ErrUnauthorizedGitTarget
		}
		content, err := r.core.OpenBackingReader(entry.NodeID, entry.Generation)
		if err != nil {
			return "", false, err
		}
		defer func() { _ = content.Close() }()
		if raw, err = io.ReadAll(io.LimitReader(content, gitrepo.MaxRefBytes)); err != nil {
			return "", false, err
		}
	} else {
		folder, err := openFolderBelow(r.view.worktreeDir, path.Dir(dotGit))
		if err != nil {
			return "", false, err
		}
		defer func() { _ = folder.Close() }()
		info, err := folder.Lstat(".git")
		if err != nil || info.IsDir() {
			return dotGit, false, err
		}
		if raw, _, err = readBoundedRegularFromRoot(folder, ".git", gitrepo.MaxRefBytes); err != nil {
			return "", false, err
		}
	}
	target, ok := strings.CutPrefix(strings.TrimSpace(string(raw)), "gitdir:")
	if !ok {
		return "", false, ErrCorruptObjectStore
	}
	return strings.TrimSpace(target), true, nil
}

// follow resolves what a .git file in rel names to a path in the root. No link is resolved: a link on
// the way fails when the repository is opened.
func (r *madeReader) follow(rel, target string) (string, bool) {
	if filepath.IsAbs(target) {
		for _, root := range []string{r.view.worktreeDir, r.view.canonWorktreeDir} {
			if below, err := filepath.Rel(root, target); root != "" && err == nil && filepath.IsLocal(below) {
				return filepath.ToSlash(below), true
			}
		}
		return "", false
	}
	joined := path.Join(rel, filepath.ToSlash(target))
	return joined, filepath.IsLocal(filepath.FromSlash(joined))
}

// open opens the Git folder at the root's path gitDir. One that lies in a private repository of the
// view, as a submodule's does, is read there.
func (r *madeReader) open(ctx context.Context, gitDir string) (*openedRepo, func(), error) {
	for rel, repo := range r.established {
		if _, _, inside := layeredfs.MatchRepoGitMetadataRel(gitDir, rel); inside {
			below := strings.TrimPrefix(strings.TrimPrefix(gitDir, path.Join(rel, ".git")), "/")
			opened, err := openViewRepo(r.m, r.view, filepath.Join(repo.privateGitDir, filepath.FromSlash(below)))
			if err != nil {
				return nil, nil, err
			}
			return opened, opened.close, nil
		}
	}
	if r.core == nil {
		opened, err := openPrivateRepo(r.view.worktreeDir, filepath.Join(r.view.worktreeDir, filepath.FromSlash(gitDir)))
		if err != nil {
			return nil, nil, err
		}
		return opened, opened.close, nil
	}
	staged, err := newCheckRepo(r.m.store.ObjectsDir())
	if err != nil {
		return nil, nil, err
	}
	// Only the worker's HEAD counts.
	err = os.Remove(filepath.Join(staged.dir, "HEAD"))
	if err == nil {
		err = r.stage(ctx, gitDir, staged.dir, func(name string) bool {
			return name == "HEAD" || name == "packed-refs" || name == "index" || strings.HasPrefix(name, "sharedindex.") ||
				strings.HasPrefix(name, "refs/") || name == "logs/refs/stash"
		})
	}
	var opened *openedRepo
	if err == nil {
		opened, err = openPrivateRepo(filepath.Dir(staged.dir), staged.dir)
	}
	if err != nil {
		staged.close()
		return nil, nil, err
	}
	return opened, func() { opened.close(); staged.close() }, nil
}

// takeObjects copies the objects of a repository that lies in the view's own storage. The worker's
// alternates are not followed.
func (r *madeReader) takeObjects(ctx context.Context, repo *openedRepo, gitDir string) error {
	if r.core == nil {
		return nil
	}
	return r.stage(ctx, gitDir, repo.path, func(name string) bool {
		return strings.HasPrefix(name, "objects/") && !strings.HasPrefix(name, "objects/info/")
	})
}

// stage writes the held files below gitDir that wanted names to dir. Links are left out.
func (r *madeReader) stage(ctx context.Context, gitDir, dir string, wanted func(name string) bool) error {
	for rel, entry := range r.held {
		name, below := strings.CutPrefix(rel, gitDir+"/")
		if !below || entry.Kind != layeredfs.EntryRegular || !wanted(name) {
			continue
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := r.copyHeld(entry, filepath.Join(dir, filepath.FromSlash(name))); err != nil {
			return fmt.Errorf("read %s: %w", rel, err)
		}
	}
	return nil
}

func (r *madeReader) copyHeld(entry layeredfs.ChangeEntry, dst string) error {
	content, err := r.core.OpenBackingReader(entry.NodeID, entry.Generation)
	if err != nil {
		return err
	}
	defer func() { _ = content.Close() }()
	if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
		return because(CauseStoreFailed, err)
	}
	file, err := os.OpenFile(dst, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return because(CauseStoreFailed, err)
	}
	_, err = io.Copy(file, content)
	return because(CauseStoreFailed, errors.Join(err, file.Close()))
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

// BuildRepository makes a repository of our own from commits a checkpoint keeps: it has their objects,
// the refs and HEAD, and none of the worker's settings or hooks. With worktree it is the .git of a
// folder whose files stand at HEAD, otherwise a bare repository. done removes it.
func (m *Manager) BuildRepository(ctx context.Context, head string, refs map[string]string, worktree bool) (dir string, done func(), err error) {
	built, err := newCheckRepo(m.store.ObjectsDir())
	if err != nil {
		return "", nil, err
	}
	defer func() {
		if err != nil {
			built.close()
		}
	}()
	var revisions, packed strings.Builder
	for _, ref := range slices.Sorted(maps.Keys(refs)) {
		if ref != "HEAD" {
			if !isValidGitRefName(ref) {
				return "", nil, fmt.Errorf("%w: ref %q", ErrCorruptObjectStore, ref)
			}
			fmt.Fprintf(&packed, "%s %s\n", refs[ref], ref)
		}
		fmt.Fprintln(&revisions, refs[ref])
	}
	args := []string{"pack-objects", "--revs", "--quiet", filepath.Join(built.dir, "objects", "pack", "pack")}
	if err := built.run(ctx, args, gitexec.Opts{Input: []byte(revisions.String())}, io.Discard); err != nil {
		return "", nil, fmt.Errorf("privategit: build a repository: %w", err)
	}
	headFile, tree := "ref: "+head+"\n", refs[head]
	if head == "" {
		headFile, tree = refs["HEAD"]+"\n", refs["HEAD"]
	}
	files := map[string]string{"HEAD": headFile, "packed-refs": "# pack-refs with: sorted \n" + packed.String()}
	if worktree {
		if tree != "" {
			if err := built.run(ctx, []string{"read-tree", tree}, gitexec.Opts{}, io.Discard); err != nil {
				return "", nil, fmt.Errorf("privategit: build a repository: %w", err)
			}
		}
		files["config"] = "[core]\n\trepositoryformatversion = 0\n\tbare = false\n"
	}
	for name, content := range files {
		if err := built.addFile(name, []byte(content)); err != nil {
			return "", nil, err
		}
	}
	if err := os.Remove(filepath.Join(built.dir, "objects", "info", "alternates")); err != nil {
		return "", nil, because(CauseStoreFailed, err)
	}
	return built.dir, built.close, nil
}
