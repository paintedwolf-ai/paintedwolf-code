//go:build darwin || linux

package fseffect

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/lycaon/lycaon/internal/fspath"
	"golang.org/x/sys/unix"
)

// entryNote is what stood at a name at one moment. The zero value is an absent entry.
type entryNote struct {
	present bool
	stat    unix.Stat_t
	digest  string
}

func noteEntry(folder int, name string) (entryNote, error) {
	var note entryNote
	err := unix.Fstatat(folder, name, &note.stat, unix.AT_SYMLINK_NOFOLLOW)
	if errors.Is(err, unix.ENOENT) {
		return entryNote{}, nil
	}
	if err != nil {
		return note, err
	}
	note.present = true
	note.digest, err = entryDigest(folder, name, note)
	return note, err
}

// unchanged compares the content too: a save can keep the size and set the
// time back. It leaves out the change time, which an exchange of names renews.
func (n entryNote) unchanged(now entryNote) bool {
	return n.present == now.present && n.stat.Dev == now.stat.Dev && n.stat.Ino == now.stat.Ino &&
		n.stat.Mode == now.stat.Mode && n.stat.Size == now.stat.Size && n.stat.Mtim == now.stat.Mtim &&
		n.digest == now.digest
}

// replaceNoted puts the staged entry at the parent's name if what was noted
// there is what it replaces. The names are exchanged and the entry that came
// out is compared, so a save by another program in between is found and put
// back, with ErrPredicateChanged. keep reports that the staged name holds
// nothing, or an entry which must not be removed.
func replaceNoted(parent *openedParent, staged string, noted entryNote, held stagingHold, inject func(stage) error) (state PublicationState, keep bool, err error) {
	ours, err := noteEntry(parent.fd, staged)
	if err != nil {
		return PublicationNotCommitted, false, err
	}
	identity, err := fspath.EntryIdentityAt(parent.fd, staged)
	if err != nil {
		return PublicationNotCommitted, false, err
	}
	if err := held.exchanging(writtenFile{Identity: identity, Digest: ours.digest}); err != nil {
		return PublicationNotCommitted, false, err
	}
	switch err := renameExchange(parent.fd, staged, parent.fd, parent.name); {
	case exclusiveRenameUnavailable(err):
		// Without an exchange, a save after this look is replaced unseen.
		current, err := noteEntry(parent.fd, parent.name)
		if err = errors.Join(err, held.notExchanged()); err != nil {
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
	came := entryNote{}
	if err = injectAt(inject, stageExchanged); err == nil {
		came, err = noteEntry(parent.fd, staged)
	}
	if err != nil {
		return PublicationReplaced, true, heldAside(parent, staged, err)
	}
	if came.unchanged(noted) {
		return PublicationReplaced, false, unix.Unlinkat(parent.fd, staged, 0)
	}
	return putBack(parent, staged, ours, came, inject)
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
				return PublicationNotCommitted, true, ErrPredicateChanged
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

var errHeldAside = errors.New("the file that stood there is kept beside it")

func heldAside(parent *openedParent, staged string, err error) error {
	return fmt.Errorf("%w: %w as %s: %w", ErrPredicateChanged, errHeldAside, filepath.Join(parent.rootPath, parent.rel, staged), err)
}

// Noted is what stood at a name when a caller began to compare it.
type Noted struct{ entry entryNote }

// Present reports whether there was an entry.
func (n Noted) Present() bool { return n.entry.present }

// Directory reports whether the entry was a directory.
func (n Noted) Directory() bool {
	return n.entry.present && n.entry.stat.Mode&unix.S_IFMT == unix.S_IFDIR
}

// Note looks at a name beneath root. Take it before the comparison it belongs to.
func Note(root *os.Root, rel string) (Noted, error) {
	parent, err := parentIn(root, rel)
	if errors.Is(err, unix.ENOENT) || errors.Is(err, unix.ENOTDIR) {
		return Noted{}, nil
	}
	if err != nil {
		return Noted{}, err
	}
	defer func() { _ = parent.held.Close() }()
	entry, err := noteEntry(parent.fd, parent.name)
	return Noted{entry: entry}, err
}

// ReplaceNoted publishes a staged file or link at a name in the same folder if
// what was noted still stands there. Otherwise the name keeps what another
// program saved and the error is ErrPredicateChanged; the staged entry is gone
// unless the error names it. The caller covers the staged entry and synchronizes
// the folder.
func ReplaceNoted(root *os.Root, staged, rel string, noted Noted, cover Staged) error {
	if !noted.Present() {
		return RenameToFree(root, staged, rel)
	}
	parent, err := parentIn(root, rel)
	if err != nil {
		return err
	}
	defer func() { _ = parent.held.Close() }()
	name := filepath.Base(staged)
	_, keep, err := replaceNoted(&parent.openedParent, name, noted.entry, cover.hold, nil)
	if err != nil && !keep {
		_ = unix.Unlinkat(parent.fd, name, 0)
	}
	return err
}

// RemoveNoted removes a file or link if it is still what was noted. It is set
// aside first and put back if it is something else.
func RemoveNoted(root *os.Root, rel string, noted Noted) error {
	parent, err := parentIn(root, rel)
	if err != nil {
		return err
	}
	defer func() { _ = parent.held.Close() }()
	aside, err := unusedRemoveName(&parent.openedParent)
	if err != nil {
		return err
	}
	directory, err := parentDirectoryIdentity(&parent.openedParent)
	if err != nil {
		return err
	}
	hold, err := holdStaging(parent.folder(), directory, aside, parent.name, true)
	if err != nil {
		return err
	}
	defer hold.retire()
	err = renameNoReplace(parent.fd, parent.name, parent.fd, aside)
	if exclusiveRenameUnavailable(err) {
		err = unix.Renameat(parent.fd, parent.name, parent.fd, aside)
	}
	if err != nil {
		if errors.Is(err, unix.ENOENT) {
			return ErrPredicateChanged
		}
		return err
	}
	came, err := noteEntry(parent.fd, aside)
	if err == nil && came.unchanged(noted.entry) {
		return unix.Unlinkat(parent.fd, aside, 0)
	}
	from := parent.openedParent
	from.name = aside
	if backErr := moveToFreeName(&from, &parent.openedParent, false); backErr != nil {
		return heldAside(&parent.openedParent, aside, errors.Join(err, backErr))
	}
	return errors.Join(ErrPredicateChanged, err)
}

type rootParent struct {
	openedParent
	held *os.File
}

func parentIn(root *os.Root, rel string) (rootParent, error) {
	folder, err := root.Open(filepath.Dir(rel))
	if err != nil {
		return rootParent{}, err
	}
	return rootParent{openedParent: openedParent{fd: int(folder.Fd()), name: filepath.Base(rel), rootPath: root.Name(), rel: filepath.Dir(rel)}, held: folder}, nil
}

// entryDigest is of a file's content or a link's text. An entry without one, or
// a file that may not be read, is compared by the rest of its note.
func entryDigest(folder int, name string, noted entryNote) (string, error) {
	switch noted.stat.Mode & unix.S_IFMT {
	case unix.S_IFREG:
	case unix.S_IFLNK:
		text, err := readLinkAt(folder, name)
		sum := sha256.Sum256([]byte(text))
		return hex.EncodeToString(sum[:]), err
	default:
		return "no digest", nil
	}
	fd, err := unix.Openat(folder, name, unix.O_RDONLY|unix.O_CLOEXEC|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
	if errors.Is(err, unix.EACCES) {
		return "no digest", nil
	}
	if err != nil {
		return "", err
	}
	file := os.NewFile(uintptr(fd), name)
	defer func() { _ = file.Close() }()
	hasher := sha256.New()
	if _, err := io.Copy(hasher, file); err != nil {
		return "", err
	}
	return hex.EncodeToString(hasher.Sum(nil)), nil
}
