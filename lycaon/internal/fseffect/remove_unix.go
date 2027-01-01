//go:build darwin || linux

package fseffect

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"

	"golang.org/x/sys/unix"

	"github.com/lycaon/lycaon/internal/fspath"
)

// Remove unlinks a file or empty directory without following symlinks.
func Remove(req RemoveRequest) (PublicationState, error) {
	parent, err := openParent(req.Location, existingParent, 0)
	if err != nil {
		return PublicationNotCommitted, err
	}
	defer parent.close()
	if err := req.validate(); err != nil {
		return PublicationNotCommitted, err
	}
	switch req.Kind {
	case RemoveLink:
		return removeLinkConditionally(parent, req)
	case RemoveFolder:
		if err := unix.Unlinkat(parent.fd, parent.name, unix.AT_REMOVEDIR); err != nil {
			return PublicationNotCommitted, err
		}
		if err := syncParentFD(parent.fd); err != nil {
			return PublicationReplaced, WithOutcome(Made, afterRename(err))
		}
		return PublicationDurable, nil
	default:
		return removeRegularConditionally(parent, req)
	}
}

var (
	testHookBeforeLinkStage  func()
	testHookBeforeLinkVerify func()
)

func removeLinkConditionally(parent *openedParent, req RemoveRequest) (PublicationState, error) {
	var st unix.Stat_t
	if err := unix.Fstatat(parent.fd, parent.name, &st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return PublicationNotCommitted, err
	}
	if st.Mode&unix.S_IFMT != unix.S_IFLNK {
		return PublicationNotCommitted, fmt.Errorf("symbolic link changed before removal")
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
		if hex.EncodeToString(digest[:]) != req.LinkSHA256 {
			return fmt.Errorf("symbolic link changed before removal")
		}
		if req.BeforeCommit == nil {
			return nil
		}
		return req.BeforeCommit(targetAt{parent: staged})
	})
}

func removeRegularConditionally(parent *openedParent, req RemoveRequest) (PublicationState, error) {
	return removeAtQuarantine(parent, "", func(staged *openedParent) error {
		target := targetAt{parent: staged}
		info, err := target.Lstat()
		if err != nil {
			return err
		}
		if !req.Kind.Matches(info.Mode()) {
			return fmt.Errorf("regular file changed before removal")
		}
		if req.BeforeCommit == nil {
			return nil
		}
		return req.BeforeCommit(target)
	})
}

func removeAtQuarantine(parent *openedParent, quarantine string, verify func(*openedParent) error) (PublicationState, error) {
	parentFD := parent.fd
	directory, err := fspath.EntryIdentityAt(parentFD, ".")
	if err != nil {
		return PublicationNotCommitted, fmt.Errorf("identify removal parent: %w", err)
	}
	fresh := quarantine == ""
	if fresh {
		quarantine, err = unusedRemoveName(parent)
		if err != nil {
			return PublicationNotCommitted, err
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
		return PublicationNotCommitted, fmt.Errorf("stage removal: %w", err)
	}
	defer held.retire()
	stagedParent := *parent
	stagedParent.name = quarantine
	if err := verify(&stagedParent); err != nil {
		if restoreErr := restoreStagedEntry(parent, quarantine); restoreErr != nil {
			return PublicationUnknown, WithOutcome(PerhapsMade, errors.Join(err, restoreErr))
		}
		return PublicationNotCommitted, err
	}
	if err := unix.Unlinkat(parentFD, quarantine, 0); err != nil {
		commitErr := fmt.Errorf("commit removal: %w", err)
		if restoreErr := restoreStagedEntry(parent, quarantine); restoreErr != nil {
			return PublicationUnknown, WithOutcome(PerhapsMade, errors.Join(commitErr, restoreErr))
		}
		return PublicationNotCommitted, commitErr
	}
	if err := syncParentFD(parentFD); err != nil {
		return PublicationReplaced, WithOutcome(Made, afterRename(err))
	}
	return PublicationDurable, nil
}

func restoreStagedEntry(parent *openedParent, quarantine string) error {
	parentFD, name := parent.fd, parent.name
	dest := parent.rel
	if dest == "" {
		dest = name
	}
	var st unix.Stat_t
	if err := unix.Fstatat(parentFD, quarantine, &st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return fmt.Errorf("preserve refused removal of %q at %q: %w", dest, quarantine, err)
	}
	if st.Mode&unix.S_IFMT == unix.S_IFDIR {
		// Directories cannot be hard-linked; restore atomically only if name is still unoccupied.
		if restoreErr := renameNoReplace(parentFD, quarantine, parentFD, name); restoreErr != nil {
			return fmt.Errorf("preserve refused removal of %q at %q: %w", dest, quarantine, restoreErr)
		}
		return syncParentFD(parentFD)
	}
	// A hard-link restore cannot replace a concurrent writer's entry.
	if restoreErr := unix.Linkat(parentFD, quarantine, parentFD, name, 0); restoreErr != nil {
		return fmt.Errorf("preserve refused removal of %q at %q: %w", dest, quarantine, restoreErr)
	}
	if unlinkErr := unix.Unlinkat(parentFD, quarantine, 0); unlinkErr != nil {
		return fmt.Errorf("finish refused removal restore of %q at %q: %w", dest, quarantine, unlinkErr)
	}
	return syncParentFD(parentFD)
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
