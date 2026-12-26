//go:build darwin || linux

package fseffect

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"

	"github.com/lycaon/lycaon/internal/fspath"
	"golang.org/x/sys/unix"
)

// Remove unlinks a file or empty directory without following symlinks.
func Remove(req RemoveRequest) error {
	parent, err := openParent(req.Location, false, 0)
	if err != nil {
		return err
	}
	defer parent.close()
	if req.LinkSHA256 != "" {
		if req.BeforeCommit != nil {
			return fmt.Errorf("conditional link removal requires LinkSHA256")
		}
		return removeLinkConditionally(parent, req.LinkSHA256)
	}
	if handled, err := removeLinkAt(parent, req); handled || err != nil {
		return err
	}
	info, err := (targetAt{parent: parent}).Lstat()
	if err != nil {
		return err
	}
	flags := 0
	if info.IsDir() {
		flags = unix.AT_REMOVEDIR
	}
	if req.BeforeCommit != nil {
		if !info.Mode().IsRegular() {
			return fmt.Errorf("conditional remove requires a regular file")
		}
		return removeRegularConditionally(parent, req)
	}
	if err := unix.Unlinkat(parent.fd, parent.name, flags); err != nil {
		return err
	}
	return fsyncFD(parent.fd)
}

var (
	testHookBeforeLinkStage  func()
	testHookBeforeLinkVerify func()
)

func removeLinkConditionally(parent *openedParent, wantSHA string) error {
	var st unix.Stat_t
	if err := unix.Fstatat(parent.fd, parent.name, &st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return err
	}
	if st.Mode&unix.S_IFMT != unix.S_IFLNK {
		return fmt.Errorf("symbolic link changed before removal")
	}
	if testHookBeforeLinkStage != nil {
		testHookBeforeLinkStage()
	}
	return removeAtQuarantine(parent, "", func(staged *openedParent) error {
		if testHookBeforeLinkVerify != nil {
			testHookBeforeLinkVerify()
		}
		var stagedSt unix.Stat_t
		if err := unix.Fstatat(staged.fd, staged.name, &stagedSt, unix.AT_SYMLINK_NOFOLLOW); err != nil {
			return err
		}
		if stagedSt.Mode&unix.S_IFMT != unix.S_IFLNK {
			return fmt.Errorf("symbolic link changed before removal")
		}
		text, err := readLinkAt(staged.fd, staged.name)
		if err != nil {
			return err
		}
		digest := sha256.Sum256([]byte(text))
		if hex.EncodeToString(digest[:]) != wantSHA {
			return fmt.Errorf("symbolic link changed before removal")
		}
		return nil
	})
}

func removeRegularConditionally(parent *openedParent, req RemoveRequest) error {
	return removeAtQuarantine(parent, "", func(staged *openedParent) error {
		return req.BeforeCommit(targetAt{parent: staged})
	})
}

func removeAtQuarantine(parent *openedParent, quarantine string, verify func(*openedParent) error) error {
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
		// Only a fresh random name is private. A recorded name can be
		// recreated between attempts and must never replace an occupant.
		err = unix.Renameat(parentFD, parent.name, parentFD, quarantine)
	}
	if err != nil {
		held.abandon()
		return fmt.Errorf("stage removal: %w", err)
	}
	defer held.retire()
	stagedParent := *parent
	stagedParent.name = quarantine
	if err := verify(&stagedParent); err != nil {
		if restoreErr := restoreStagedEntry(parentFD, quarantine, parent.name); restoreErr != nil {
			return errors.Join(err, restoreErr)
		}
		return err
	}
	if err := unix.Unlinkat(parentFD, quarantine, 0); err != nil {
		return fmt.Errorf("commit removal: %w", err)
	}
	return fsyncFD(parentFD)
}

func restoreStagedEntry(parentFD int, quarantine, name string) error {
	var st unix.Stat_t
	if err := unix.Fstatat(parentFD, quarantine, &st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return fmt.Errorf("preserve refused removal at %q: %w", quarantine, err)
	}
	if st.Mode&unix.S_IFMT == unix.S_IFDIR {
		// Directories cannot be hard-linked; restore atomically only if name is still unoccupied.
		if restoreErr := renameNoReplace(parentFD, quarantine, parentFD, name); restoreErr != nil {
			return fmt.Errorf("preserve refused removal at %q: %w", quarantine, restoreErr)
		}
		return fsyncFD(parentFD)
	}
	// A hard-link restore cannot replace a concurrent writer's entry.
	if restoreErr := unix.Linkat(parentFD, quarantine, parentFD, name, 0); restoreErr != nil {
		return fmt.Errorf("preserve refused removal at %q: %w", quarantine, restoreErr)
	}
	if unlinkErr := unix.Unlinkat(parentFD, quarantine, 0); unlinkErr != nil {
		return fmt.Errorf("finish refused removal restore: %w", unlinkErr)
	}
	return fsyncFD(parentFD)
}

func unusedRemoveName(parent *openedParent) (string, error) {
	for range 64 {
		var nonce [12]byte
		if _, err := rand.Read(nonce[:]); err != nil {
			return "", fmt.Errorf("randomize removal: %w", err)
		}
		name := ".paintedwolf-remove-" + hex.EncodeToString(nonce[:])
		var st unix.Stat_t
		err := unix.Fstatat(parent.fd, name, &st, unix.AT_SYMLINK_NOFOLLOW)
		if errors.Is(err, unix.ENOENT) {
			return name, nil
		}
		if err != nil {
			return "", fmt.Errorf("inspect removal staging name: %w", err)
		}
	}
	return "", fmt.Errorf("stage removal: exhausted unique names")
}

// removeLinkAt handles an unconditional link entry under the held parent
// without opening its target. A regular entry remains with Remove's ordinary path.
func removeLinkAt(parent *openedParent, req RemoveRequest) (bool, error) {
	var st unix.Stat_t
	if err := unix.Fstatat(parent.fd, parent.name, &st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return false, err
	}
	if st.Mode&unix.S_IFMT != unix.S_IFLNK {
		return false, nil
	}
	if req.BeforeCommit != nil {
		return true, fmt.Errorf("conditional link removal requires LinkSHA256")
	}
	if err := unix.Unlinkat(parent.fd, parent.name, 0); err != nil {
		return true, err
	}
	return true, fsyncFD(parent.fd)
}
