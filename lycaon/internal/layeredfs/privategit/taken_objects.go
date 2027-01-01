package privategit

import (
	"context"
	"fmt"
	"strings"

	"github.com/lycaon/lycaon/internal/layeredfs"
)

// A clone can have any size, and its object files do not change once they are written. So a checkpoint
// copies them before it holds a mounted view, and during the hold only what differs by then.

// TakenObjects are object files of the repositories the worker made in one root of a view.
type TakenObjects struct {
	repos map[string]takenRepo
}

// takenRepo is a check repository that has only object files, and the entry each was copied from, by its
// name in the Git folder.
type takenRepo struct {
	staged *checkRepo
	files  map[string]layeredfs.ChangeEntry
}

// Close removes the copies that no repository uses.
func (t *TakenObjects) Close() {
	if t == nil {
		return
	}
	for _, repo := range t.repos {
		repo.staged.close()
	}
	t.repos = nil
}

// give hands over the copies from gitDir. The receiver of staged closes it.
func (t *TakenObjects) give(gitDir string) (*checkRepo, map[string]layeredfs.ChangeEntry) {
	if t == nil {
		return nil, nil
	}
	repo := t.repos[gitDir]
	delete(t.repos, gitDir)
	return repo.staged, repo.files
}

// TakeObjects copies the object files of the repositories that MadeRepositories would save now. Programs
// may go on running: what cannot be read now is left to MadeRepositories.
func (m *Manager) TakeObjects(ctx context.Context, viewID string, source MadeSource) (_ *TakenObjects, err error) {
	view := m.viewByID(viewID)
	if view == nil {
		return nil, nil
	}
	established, err := view.readyRepositories()
	if err != nil {
		return nil, err
	}
	reader := madeReader{m: m, view: view, established: established, source: source, held: map[string]layeredfs.ChangeEntry{}, refsOnly: true}
	taken := &TakenObjects{repos: map[string]takenRepo{}}
	defer func() {
		if err != nil {
			taken.Close()
		}
	}()
	for _, rel := range reader.find() {
		if leftOutFolder(rel, source.LeftOut) != "" {
			continue
		}
		made, err := reader.read(ctx, rel)
		if err != nil {
			return nil, err
		}
		if made == nil {
			continue
		}
		made.Close()
		if _, known := taken.repos[made.gitDir]; known || made.Unsaved != "" || made.staged == nil {
			continue
		}
		staged, err := newCheckRepo(m.store.ObjectsDir())
		if err != nil {
			return nil, err
		}
		repo := takenRepo{staged: staged, files: map[string]layeredfs.ChangeEntry{}}
		taken.repos[made.gitDir] = repo
		if err := reader.takeNow(ctx, made.gitDir, repo); err != nil {
			return nil, err
		}
	}
	return taken, nil
}

func (r *madeReader) takeNow(ctx context.Context, gitDir string, repo takenRepo) error {
	err := r.stage(ctx, gitDir, isObjectFile, func(name string, entry layeredfs.ChangeEntry) error {
		content, err := r.source.Open(entry)
		if err != nil {
			// Git may have removed it meanwhile.
			return nil
		}
		defer func() { _ = content.Close() }()
		repo.files[name] = entry
		return repo.staged.addCopy(name, content)
	})
	if err == nil {
		return nil
	}
	return (&MadeRepository{}).leaveOut(ctx, err)
}

// takeObjects gives made's copy exactly the object files that its Git folder has now. The worker's
// alternates are not followed.
func (r *madeReader) takeObjects(ctx context.Context, made *MadeRepository) error {
	if made.staged == nil {
		return nil
	}
	err := r.stage(ctx, made.gitDir, isObjectFile, func(name string, entry layeredfs.ChangeEntry) error {
		before, taken := made.taken[name]
		delete(made.taken, name)
		if taken && sameFile(before, entry) {
			return nil
		}
		if taken {
			if err := made.staged.remove(name); err != nil {
				return err
			}
		}
		return r.copyHeld(entry, made.staged, name)
	})
	if err != nil {
		return err
	}
	// Git repacks and removes files. An index over packs must not find some that are only half here.
	for name := range made.taken {
		if err := made.staged.remove(name); err != nil {
			return err
		}
	}
	made.taken = nil
	return nil
}

// sameFile reports whether nothing was written between two entries of one name. Git renews the time of an
// object that it would write again, so the time says nothing.
func sameFile(before, now layeredfs.ChangeEntry) bool {
	return before.NodeID == now.NodeID && before.Generation == now.Generation && before.Writes == now.Writes
}

func isObjectFile(name string) bool {
	return strings.HasPrefix(name, "objects/") && !strings.HasPrefix(name, "objects/info/")
}

// stage uses the files below gitDir that wanted names. A link among them is not followed.
func (r *madeReader) stage(ctx context.Context, gitDir string, wanted func(name string) bool, use func(name string, entry layeredfs.ChangeEntry) error) error {
	for rel, entry := range r.held {
		name, below := strings.CutPrefix(rel, gitDir+"/")
		if below && entry.Kind == layeredfs.EntrySymlink && (wanted(name) || wanted(name+"/")) {
			return fmt.Errorf("read %s: %w", rel, errNotFollowed)
		}
		if !below || entry.Kind != layeredfs.EntryRegular || !wanted(name) {
			continue
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := use(name, entry); err != nil {
			return fmt.Errorf("read %s: %w", rel, err)
		}
	}
	return nil
}

func (r *madeReader) copyHeld(entry layeredfs.ChangeEntry, staged *checkRepo, name string) error {
	content, err := r.source.Open(entry)
	if err != nil {
		return err
	}
	defer func() { _ = content.Close() }()
	return staged.addCopy(name, content)
}
