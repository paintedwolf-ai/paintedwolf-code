//go:build darwin || linux

package fseffect

import (
	"errors"
	"fmt"
	"path/filepath"

	"golang.org/x/sys/unix"
)

// entryNote is what stood at a name at one moment. The zero value is an absent entry.
type entryNote struct {
	present bool
	stat    unix.Stat_t
}

func noteEntry(folder int, name string) (entryNote, error) {
	var note entryNote
	err := unix.Fstatat(folder, name, &note.stat, unix.AT_SYMLINK_NOFOLLOW)
	if errors.Is(err, unix.ENOENT) {
		return entryNote{}, nil
	}
	note.present = err == nil
	return note, err
}

// unchanged leaves out the change time, which an exchange of names renews.
func (n entryNote) unchanged(now entryNote) bool {
	return n.present == now.present && n.stat.Dev == now.stat.Dev && n.stat.Ino == now.stat.Ino &&
		n.stat.Mode == now.stat.Mode && n.stat.Size == now.stat.Size && n.stat.Mtim == now.stat.Mtim
}

// replaceNoted puts the staged entry at the parent's name if what was noted
// there is what it replaces. The names are exchanged and the entry that came
// out is compared, so a save by another program in between is found and put
// back, with ErrPredicateChanged. keep reports that the staged name holds an
// entry which must not be removed.
func replaceNoted(parent *openedParent, staged string, noted entryNote, inject func(stage) error) (state PublicationState, keep bool, err error) {
	ours, err := noteEntry(parent.fd, staged)
	if err != nil {
		return PublicationNotCommitted, false, err
	}
	switch err := renameExchange(parent.fd, staged, parent.fd, parent.name); {
	case exclusiveRenameUnavailable(err):
		// Without an exchange, a save after this look is replaced unseen.
		current, err := noteEntry(parent.fd, parent.name)
		if err != nil {
			return PublicationNotCommitted, false, err
		}
		if !noted.unchanged(current) {
			return PublicationNotCommitted, false, ErrPredicateChanged
		}
		if err := unix.Renameat(parent.fd, staged, parent.fd, parent.name); err != nil {
			return PublicationNotCommitted, false, err
		}
		return PublicationReplaced, false, nil
	case errors.Is(err, unix.ENOENT):
		return PublicationNotCommitted, false, ErrPredicateChanged
	case err != nil:
		return PublicationNotCommitted, false, err
	}
	held := entryNote{}
	if err = injectAt(inject, stageExchanged); err == nil {
		held, err = noteEntry(parent.fd, staged)
	}
	if err != nil {
		return PublicationReplaced, true, heldAside(parent, staged, err)
	}
	if held.unchanged(noted) {
		return PublicationReplaced, false, unix.Unlinkat(parent.fd, staged, 0)
	}
	return putBack(parent, staged, ours, held, inject)
}

// putBack returns held, another program's save under the staged name, to its
// place, where put stands. If something other than put comes out, that is a
// newer save and goes back in turn; the last one stands at the name in the end.
func putBack(parent *openedParent, staged string, put, held entryNote, inject func(stage) error) (PublicationState, bool, error) {
	for {
		if err := injectAt(inject, stagePuttingBack); err != nil {
			return PublicationReplaced, true, heldAside(parent, staged, err)
		}
		err := renameExchange(parent.fd, staged, parent.fd, parent.name)
		if errors.Is(err, unix.ENOENT) {
			err = renameNoReplace(parent.fd, staged, parent.fd, parent.name)
			if errors.Is(err, unix.EEXIST) {
				continue
			}
			if err == nil {
				return PublicationNotCommitted, false, ErrPredicateChanged
			}
		}
		var came entryNote
		if err == nil {
			came, err = noteEntry(parent.fd, staged)
		}
		if err != nil {
			return PublicationReplaced, true, heldAside(parent, staged, err)
		}
		if came.unchanged(put) {
			return PublicationNotCommitted, false, ErrPredicateChanged
		}
		put, held = held, came
	}
}

func heldAside(parent *openedParent, staged string, err error) error {
	return fmt.Errorf("%w: the file that stood there is kept as %s: %w", ErrPredicateChanged, filepath.Join(parent.rootPath, parent.rel, staged), err)
}
