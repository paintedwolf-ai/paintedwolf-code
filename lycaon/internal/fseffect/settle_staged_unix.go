//go:build darwin || linux

package fseffect

import (
	"bytes"
	"crypto/rand"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"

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

// settling keeps one call from taking the notes another one reads for a running engine's.
var settling sync.Mutex

// SettleStaged ends what engines that are gone left under hidden names. What
// they wrote and did not publish is removed. Anything else goes back to its
// name; if a newer file has that, it stays and is returned. It runs before
// anything reads a project. A note whose folder is not there waits for a later
// call.
func SettleStaged(dir string) ([]KeptFile, error) {
	settling.Lock()
	defer settling.Unlock()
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
	rememberKept(kept)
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
	// A last line without its end would run into the next one.
	end := int64(bytes.LastIndexByte(raw, '\n') + 1)
	if err := lock.file.Truncate(end); err != nil {
		return nil, err
	}
	waiting := false
	for _, note := range sortedNotes(notes) {
		settled, settleErr := settleNote(note, written[note.ID])
		if errors.Is(settleErr, errHeldAside) {
			kept = append(kept, KeptFile{Path: filepath.Join(note.Folder, note.Name), Target: filepath.Join(note.Folder, note.Target)})
			settled, settleErr = false, nil
			if !note.Kept {
				note.Kept = true
				end, settleErr = keepNote(lock.file, note, end)
			}
		}
		err = errors.Join(err, settleErr)
		waiting = waiting || !settled
	}
	if waiting || err != nil {
		return kept, err
	}
	return kept, os.Remove(path)
}

func keepNote(file *os.File, note stagedNote, end int64) (int64, error) {
	raw, err := json.Marshal(stagedLine{Note: &note})
	if err != nil {
		return end, err
	}
	written, err := file.WriteAt(append(raw, '\n'), end)
	return end + int64(written), errors.Join(err, file.Sync())
}

func sortedNotes(notes map[uint64]stagedNote) []stagedNote {
	out := make([]stagedNote, 0, len(notes))
	for _, note := range notes {
		out = append(out, note)
	}
	slices.SortFunc(out, func(a, b stagedNote) int { return int(a.ID) - int(b.ID) }) //nolint:gosec // Line counts stay small.
	return out
}

// settleNote returns errHeldAside for an entry that has to stay as it is.
func settleNote(note stagedNote, ours writtenFile) (settled bool, err error) {
	fd, err := unix.Open(note.Folder, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if errors.Is(err, unix.ENOENT) || errors.Is(err, unix.ENOTDIR) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	defer func() { _ = unix.Close(fd) }()
	identity, err := fspath.EntryIdentityAt(fd, ".")
	if err != nil {
		return false, err
	}
	if !fspath.SameEntryAcrossRestart(note.FolderID, identity) {
		return false, nil
	}
	parent := &openedParent{rootPath: note.Folder, fd: fd, name: note.Target}
	entry, err := noteEntry(fd, note.Name)
	if err != nil || !entry.present {
		return err == nil, err
	}
	if note.Kept {
		return false, errHeldAside
	}
	mine := !note.Aside
	if mine && ours.Identity != "" {
		if mine, err = ours.is(fd, note.Name); err != nil {
			return false, err
		}
	}
	if mine {
		err = removeWritten(fd, note.Name, entry)
	} else {
		err = returnEntry(parent, note.Name, entry, ours)
	}
	if err != nil {
		return false, err
	}
	return true, fsyncFD(fd)
}

func removeWritten(folder int, name string, entry entryNote) error {
	flags := 0
	if entry.stat.Mode&unix.S_IFMT == unix.S_IFDIR {
		flags = unix.AT_REMOVEDIR
	}
	err := unix.Unlinkat(folder, name, flags)
	if errors.Is(err, unix.ENOTEMPTY) || errors.Is(err, unix.EEXIST) {
		return errHeldAside
	}
	return err
}

// returnEntry puts what was moved out of the way back under its name, if that is
// free or holds what this write put there.
func returnEntry(parent *openedParent, hidden string, entry entryNote, ours writtenFile) error {
	current, err := noteEntry(parent.fd, parent.name)
	if err != nil {
		return err
	}
	if !current.present {
		from := *parent
		from.name = hidden
		err := moveToFreeName(&from, parent, false)
		if errors.Is(err, os.ErrExist) {
			return errHeldAside
		}
		return err
	}
	if ours.Identity == "" || current.digest != ours.Digest {
		return errHeldAside
	}
	if same, err := ours.is(parent.fd, parent.name); err != nil {
		return err
	} else if !same {
		return errHeldAside
	}
	_, keep, err := putBack(parent, hidden, current, entry, nil)
	if errors.Is(err, errHeldAside) || !errors.Is(err, ErrPredicateChanged) {
		return err
	}
	if keep {
		return nil
	}
	return unix.Unlinkat(parent.fd, hidden, 0)
}

func (w writtenFile) is(folder int, name string) (bool, error) {
	identity, err := fspath.EntryIdentityAt(folder, name)
	return err == nil && fspath.SameEntryAcrossRestart(w.Identity, identity), err
}
