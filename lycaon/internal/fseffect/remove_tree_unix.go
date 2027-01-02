//go:build darwin || linux

package fseffect

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path"

	"golang.org/x/sys/unix"

	"github.com/lycaon/lycaon/internal/fspath"
)

// Remove deletes the entry at loc after proving it is still expected.
func (r TreeRemoval) Remove(loc Location, expected string) error {
	parent, err := openParent(loc, existingParent, 0)
	if err != nil {
		return err
	}
	defer parent.close()
	identity, err := fspath.EntryIdentityAt(parent.fd, parent.name)
	if err != nil {
		return err
	}
	if !fspath.SameEntryAcrossRestart(expected, identity) {
		return ErrPostcondition
	}
	if err := r.removeAt(parent.fd, parent.name, ".", expected); err != nil {
		return WithOutcome(PerhapsMade, treeWalkError(err))
	}
	return WithOutcome(Made, syncParentFD(parent.fd))
}

func (r *TreeRemoval) removeAt(parent int, name, rel, expected string) (result error) {
	var stat unix.Stat_t
	if err := unix.Fstatat(parent, name, &stat, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return err
	}
	if stat.Mode&unix.S_IFMT != unix.S_IFDIR {
		if r.Entries != nil {
			return r.removePlannedLeaf(parent, name, rel, uint32(stat.Mode&unix.S_IFMT))
		}
		if expected == "" {
			if err := r.beforeUnlink(); err != nil {
				return err
			}
			return unix.Unlinkat(parent, name, 0)
		}
		// A selected root may itself be a leaf. Check the entry moved
		// aside, since the root name can change after Remove inspected it.
		_, err := removeAtQuarantine(&openedParent{fd: parent, name: name}, "", func(staged *openedParent) error {
			actual, err := fspath.EntryIdentityAt(staged.fd, staged.name)
			if err != nil {
				return err
			}
			if !fspath.SameEntryAcrossRestart(expected, actual) {
				return ErrPostcondition
			}
			return r.beforeUnlink()
		})
		return err
	}
	if !r.permitsDirectory(rel) {
		return ErrPostcondition
	}
	fd, err := unix.Openat(parent, name, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return err
	}
	dir := os.NewFile(uintptr(fd), name)
	defer func() { _ = dir.Close() }()
	var opened unix.Stat_t
	if err := unix.Fstat(fd, &opened); err != nil {
		return err
	}
	if stat.Dev != opened.Dev || stat.Ino != opened.Ino {
		return ErrPostcondition
	}
	if expected != "" {
		id, err := fspath.FileIdentity(dir)
		if err != nil {
			return err
		}
		if !fspath.SameEntryAcrossRestart(expected, id) {
			return ErrPostcondition
		}
	}
	if r.Entries != nil {
		recorded := r.Entries[rel].Mode
		actual := os.FileMode(opened.Mode).Perm()
		if actual != recorded && actual != recorded|0o700 {
			return ErrPostcondition
		}
	}
	if opened.Mode&0o700 != 0o700 {
		if err := unix.Fchmod(fd, uint32(opened.Mode)|0o700); err != nil {
			return err
		}
	}
	if r.Entries != nil && r.Entries[rel].Mode&0o700 != 0o700 {
		restoreMode := (uint32(opened.Mode) &^ 0o777) | uint32(r.Entries[rel].Mode)
		defer func() {
			if result != nil {
				result = errors.Join(result, unix.Fchmod(fd, restoreMode))
			}
		}()
	}
	var kept error
	for {
		names, err := dir.Readdirnames(256)
		for _, child := range names {
			if err := r.keep(&kept, r.removeAt(fd, child, path.Join(rel, child), "")); err != nil {
				return err
			}
		}
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return errors.Join(kept, err)
		}
	}
	if kept != nil {
		return kept
	}
	if err := syncParentFD(fd); err != nil {
		return err
	}
	if r.Entries != nil && r.VerifyBeforeUnlink != nil {
		if err := r.VerifyBeforeUnlink(rel, r.Entries[rel]); err != nil {
			return err
		}
	}
	if err := r.beforeUnlink(); err != nil {
		return err
	}
	if err := unix.Fstatat(parent, name, &stat, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return err
	}
	if stat.Dev != opened.Dev || stat.Ino != opened.Ino {
		return ErrPostcondition
	}
	err = unix.Unlinkat(parent, name, unix.AT_REMOVEDIR)
	if errors.Is(err, unix.ENOTEMPTY) {
		return errors.Join(ErrPostcondition, err)
	}
	return err
}

func (r *TreeRemoval) removePlannedLeaf(fd int, name, rel string, mode uint32) error {
	entry := r.Entries[rel]
	parent := &openedParent{fd: fd, name: name}
	if !(entry.Kind == "file" && mode == unix.S_IFREG || entry.Kind == "symlink" && mode == unix.S_IFLNK) {
		return ErrPostcondition
	}
	var quarantine string
	if r.Nonce != "" {
		quarantine = path.Base(entry.RemovalPath(r.Nonce))
	}
	if mode == unix.S_IFREG {
		return r.removePlannedRegular(parent, quarantine, rel, entry)
	}
	verify := func(staged *openedParent) error {
		var st unix.Stat_t
		if err := unix.Fstatat(staged.fd, staged.name, &st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
			return err
		}
		if uint32(st.Mode&unix.S_IFMT) != unix.S_IFLNK {
			return ErrPostcondition
		}
		target, err := readLinkAt(staged.fd, staged.name)
		if err != nil {
			return err
		}
		if target != entry.Target {
			return ErrPostcondition
		}
		if r.VerifyBeforeUnlink != nil {
			if err := r.VerifyBeforeUnlink(rel, entry); err != nil {
				return err
			}
		}
		if err := r.beforeUnlink(); err != nil {
			return err
		}
		var current unix.Stat_t
		if err := unix.Fstatat(staged.fd, staged.name, &current, unix.AT_SYMLINK_NOFOLLOW); err != nil {
			return err
		}
		if current.Dev != st.Dev || current.Ino != st.Ino || current.Ctim != st.Ctim || current.Mtim != st.Mtim || current.Size != st.Size {
			return ErrPostcondition
		}
		return nil
	}
	_, err := removeAtQuarantine(parent, quarantine, verify)
	return err
}

func (r *TreeRemoval) removePlannedRegular(parent *openedParent, quarantine, rel string, entry TreeEntry) error {
	parentFD := parent.fd
	directory, err := fspath.EntryIdentityAt(parentFD, ".")
	if err != nil {
		return fmt.Errorf("identify removal parent: %w", err)
	}
	fresh := quarantine == ""
	if fresh {
		quarantine, err = unusedRemoveName(parent)
		if err != nil {
			return err
		}
	}
	held := holdStaging(directory, quarantine)
	err = renameExclusive(parentFD, parent.name, parentFD, quarantine)
	if fresh && errors.Is(err, ErrUnsupported) {
		err = unix.Renameat(parentFD, parent.name, parentFD, quarantine)
	}
	if err != nil {
		held.abandon()
		return fmt.Errorf("stage removal: %w", err)
	}
	defer held.retire()

	restore := func(cause error) error {
		if restoreErr := restoreStagedEntry(parent, quarantine); restoreErr != nil {
			return errors.Join(cause, restoreErr)
		}
		return cause
	}
	fileFD, err := unix.Openat(parentFD, quarantine, unix.O_RDONLY|unix.O_CLOEXEC|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_NOCTTY, 0)
	if err != nil {
		return restore(err)
	}
	heldFile := os.NewFile(uintptr(fileFD), quarantine)
	defer func() { _ = heldFile.Close() }()

	var st unix.Stat_t
	if err := unix.Fstat(fileFD, &st); err != nil {
		return restore(err)
	}
	if st.Mode&unix.S_IFMT != unix.S_IFREG || st.Size != entry.Size || os.FileMode(st.Mode).Perm() != entry.Mode {
		return restore(ErrPostcondition)
	}
	h := sha256.New()
	n, err := io.Copy(h, heldFile)
	if err != nil {
		return restore(err)
	}
	if n != entry.Size || hex.EncodeToString(h.Sum(nil)) != entry.SHA256 {
		return restore(ErrPostcondition)
	}
	if r.VerifyBeforeUnlink != nil {
		if err := r.VerifyBeforeUnlink(rel, entry); err != nil {
			return restore(err)
		}
	}
	if err := r.beforeUnlink(); err != nil {
		return restore(err)
	}
	var current unix.Stat_t
	if err := unix.Fstatat(parentFD, quarantine, &current, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return restore(err)
	}
	if current.Dev != st.Dev || current.Ino != st.Ino || current.Ctim != st.Ctim || current.Mtim != st.Mtim || current.Size != st.Size {
		return restore(ErrPostcondition)
	}
	if err := unix.Unlinkat(parentFD, quarantine, 0); err != nil {
		return restore(fmt.Errorf("commit removal: %w", err))
	}
	// Detect late writes through an already-open descriptor during unlink.
	var afterSt unix.Stat_t
	if statErr := unix.Fstat(fileFD, &afterSt); statErr != nil {
		return fmt.Errorf("verify unlinked file %s: %w", rel, statErr)
	}
	if afterSt.Size != st.Size || afterSt.Mtim != st.Mtim {
		rescueErr := rescueUnlinkedFile(parentFD, parent.name, heldFile, entry.Mode)
		return errors.Join(fmt.Errorf("source file %s changed during removal: %w", rel, ErrPostcondition), rescueErr)
	}
	return syncParentFD(parentFD)
}

func rescueUnlinkedFile(parentFD int, name string, heldFile *os.File, mode os.FileMode) error {
	if _, err := heldFile.Seek(0, io.SeekStart); err != nil {
		return fmt.Errorf("rescue lost late writes for %q: seek: %w", name, err)
	}
	tempName, err := unusedRemoveName(&openedParent{fd: parentFD, name: name})
	if err != nil {
		return fmt.Errorf("rescue lost late writes for %q: %w", name, err)
	}
	outFD, err := unix.Openat(parentFD, tempName, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL|unix.O_CLOEXEC|unix.O_NOFOLLOW, uint32(mode.Perm()))
	if err != nil {
		return fmt.Errorf("rescue lost late writes for %q: create %q: %w", name, tempName, err)
	}
	_, copyErr := io.Copy(fdWriter(outFD), heldFile)
	var syncErr error
	if copyErr == nil {
		_, syncErr = fsyncFD(outFD)
	}
	closeErr := unix.Close(outFD)
	if err := errors.Join(copyErr, syncErr, closeErr); err != nil {
		unlinkErr := unix.Unlinkat(parentFD, tempName, 0)
		return fmt.Errorf("rescue lost late writes for %q: %w", name, errors.Join(err, unlinkErr))
	}
	if renameErr := renameExclusive(parentFD, tempName, parentFD, name); renameErr != nil {
		dirSyncErr := syncParentFD(parentFD)
		return errors.Join(fmt.Errorf("saved changed file at %q (could not restore %q: %w)", tempName, name, renameErr), dirSyncErr)
	}
	dirSyncErr := syncParentFD(parentFD)
	return errors.Join(fmt.Errorf("saved changed file at %q", name), dirSyncErr)
}
