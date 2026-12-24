//go:build darwin || linux

package fseffect

import (
	"crypto/rand"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/fssync"
	"golang.org/x/sys/unix"
)

// KeepStagedNotes makes this engine note every hidden entry before it creates
// it, except in its own state. projectFolders are the parts of stateFolder that
// hold project files. dir holds one file for each running engine. The returned
// function ends the notes.
func KeepStagedNotes(dir, stateFolder string, projectFolders ...string) (func() error, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	lock, err := CreateExclusiveFileLock(filepath.Join(dir, rand.Text()+stagedNotesSuffix))
	if err != nil {
		return nil, err
	}
	folder, err := os.Open(dir)
	if err == nil {
		err = errors.Join(fssync.FD(int(folder.Fd())), folder.Close())
	}
	if err != nil {
		return nil, errors.Join(err, lock.Unlock())
	}
	notes := newStagedNotes(lock, lock.file, stateFolder, projectFolders)
	keptNotes.Lock()
	keptNotes.notes = notes
	keptNotes.Unlock()
	return notes.close, nil
}

// close leaves the file for the next start if a hidden entry is still there.
func (n *stagedNotes) close() error {
	keptNotes.Lock()
	if keptNotes.notes == n {
		keptNotes.notes = nil
	}
	keptNotes.Unlock()
	n.mu.Lock()
	defer n.mu.Unlock()
	var err error
	if n.open == 0 {
		err = os.Remove(n.file.Name())
	}
	return errors.Join(err, n.lock.Unlock())
}

// SettleStaged ends what engines that are gone left under hidden names. What
// they wrote and did not publish is removed. Anything else goes back to its
// name; if a newer file has that, it stays and is returned. It runs before
// anything reads a project. A note whose folder is not there waits for a later
// call.
func SettleStaged(dir string) ([]KeptFile, error) {
	entries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var kept []KeptFile
	for _, entry := range entries {
		if !strings.HasSuffix(entry.Name(), stagedNotesSuffix) {
			continue
		}
		found, settleErr := settleEngineNotes(filepath.Join(dir, entry.Name()))
		kept, err = append(kept, found...), errors.Join(err, settleErr)
	}
	return kept, err
}

func settleEngineNotes(path string) (kept []KeptFile, err error) {
	lock, err := TryLockFile(path)
	if errors.Is(err, ErrFileLockBusy) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer func() { err = errors.Join(err, lock.Unlock()) }()
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	notes, written, err := openNotes(raw)
	if err != nil {
		return nil, err
	}
	waiting := false
	for _, note := range sortedNotes(notes) {
		settled, file, settleErr := settleNote(note, written[note.ID])
		err = errors.Join(err, settleErr)
		waiting = waiting || !settled
		if file != nil {
			kept = append(kept, *file)
		}
	}
	if waiting || err != nil {
		return kept, err
	}
	return kept, os.Remove(path)
}

func sortedNotes(notes map[uint64]stagedNote) []stagedNote {
	out := make([]stagedNote, 0, len(notes))
	for _, note := range notes {
		out = append(out, note)
	}
	slices.SortFunc(out, func(a, b stagedNote) int { return int(a.ID) - int(b.ID) }) //nolint:gosec // Line counts stay small.
	return out
}

func settleNote(note stagedNote, ours writtenFile) (settled bool, kept *KeptFile, err error) {
	fd, err := unix.Open(note.Folder, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if errors.Is(err, unix.ENOENT) || errors.Is(err, unix.ENOTDIR) {
		return false, nil, nil
	}
	if err != nil {
		return false, nil, err
	}
	defer func() { _ = unix.Close(fd) }()
	identity, err := fspath.EntryIdentityAt(fd, ".")
	if err != nil {
		return false, nil, err
	}
	if !fspath.SameEntryAcrossRestart(note.FolderID, identity) {
		return false, nil, nil
	}
	parent := &openedParent{rootPath: note.Folder, fd: fd, name: note.Target}
	entry, err := noteEntry(fd, note.Name)
	if err != nil || !entry.present {
		return err == nil, nil, err
	}
	mine := !note.Aside
	if mine && ours.Identity != "" {
		if mine, err = ours.is(fd, note.Name); err != nil {
			return false, nil, err
		}
	}
	if mine {
		return settledRemoval(fd, note, entry)
	}
	back, err := returnEntry(parent, note.Name, entry, ours)
	if err != nil {
		return false, nil, err
	}
	if !back {
		return true, &KeptFile{Path: filepath.Join(note.Folder, note.Name), Target: filepath.Join(note.Folder, note.Target)}, nil
	}
	return true, nil, fsyncFD(fd)
}

func settledRemoval(folder int, note stagedNote, entry entryNote) (bool, *KeptFile, error) {
	flags := 0
	if entry.stat.Mode&unix.S_IFMT == unix.S_IFDIR {
		flags = unix.AT_REMOVEDIR
	}
	err := unix.Unlinkat(folder, note.Name, flags)
	if errors.Is(err, unix.ENOTEMPTY) || errors.Is(err, unix.EEXIST) {
		return true, &KeptFile{Path: filepath.Join(note.Folder, note.Name), Target: filepath.Join(note.Folder, note.Target)}, nil
	}
	if err != nil {
		return false, nil, err
	}
	return true, nil, fsyncFD(folder)
}

// returnEntry puts what was moved out of the way back under its name, if that is
// free or holds what this write put there.
func returnEntry(parent *openedParent, hidden string, entry entryNote, ours writtenFile) (bool, error) {
	current, err := noteEntry(parent.fd, parent.name)
	if err != nil {
		return false, err
	}
	if !current.present {
		from := *parent
		from.name = hidden
		err := moveToFreeName(&from, parent, false)
		if errors.Is(err, os.ErrExist) {
			return false, nil
		}
		return err == nil, err
	}
	if ours.Identity == "" || current.digest != ours.Digest {
		return false, nil
	}
	if same, err := ours.is(parent.fd, parent.name); err != nil || !same {
		return false, err
	}
	_, keep, err := putBack(parent, hidden, current, entry, nil)
	if errors.Is(err, errHeldAside) {
		return false, nil
	}
	if !errors.Is(err, ErrPredicateChanged) {
		return false, err
	}
	if keep {
		return true, nil
	}
	return true, unix.Unlinkat(parent.fd, hidden, 0)
}

func (w writtenFile) is(folder int, name string) (bool, error) {
	identity, err := fspath.EntryIdentityAt(folder, name)
	return err == nil && fspath.SameEntryAcrossRestart(w.Identity, identity), err
}
