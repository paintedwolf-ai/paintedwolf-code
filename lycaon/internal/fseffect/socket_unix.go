//go:build darwin || linux

package fseffect

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"

	"golang.org/x/sys/unix"
)

// HeldSocketParent pins a Unix socket's parent directory descriptor across
// pre-bind validation, bind identity capture, and TOCTOU-free quarantine removal.
type HeldSocketParent struct {
	mu       sync.Mutex
	parentFD int
	name     string
	owned    bool
	ownedDev uint64
	ownedIno uint64
	closed   bool
}

// OpenSocketParent opens and holds the socket's real (non-symlink) parent
// directory descriptor and refuses any pre-existing occupant at sockPath.
func OpenSocketParent(sockPath string) (*HeldSocketParent, error) {
	parentDir := filepath.Dir(sockPath)
	name := filepath.Base(sockPath)
	if name == "" || name == "." || name == ".." {
		return nil, fmt.Errorf("invalid socket name %q", sockPath)
	}
	fd, err := unix.Open(parentDir, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, fmt.Errorf("open socket parent %s: %w", parentDir, err)
	}
	var st unix.Stat_t
	err = unix.Fstatat(fd, name, &st, unix.AT_SYMLINK_NOFOLLOW)
	if err == nil {
		_ = unix.Close(fd)
		return nil, fmt.Errorf("socket path %q already exists: %w", sockPath, os.ErrExist)
	}
	if !errors.Is(err, unix.ENOENT) {
		_ = unix.Close(fd)
		return nil, fmt.Errorf("stat socket path %s: %w", sockPath, err)
	}
	return &HeldSocketParent{
		parentFD: fd,
		name:     name,
	}, nil
}

// RecordBound verifies via the held parent fd that the bound entry is a socket
// and pins its (dev, ino) identity for subsequent cleanup.
func (h *HeldSocketParent) RecordBound() error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed || h.parentFD < 0 {
		return errors.New("socket parent closed")
	}
	var st unix.Stat_t
	if err := unix.Fstatat(h.parentFD, h.name, &st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return fmt.Errorf("stat bound socket %s: %w", h.name, err)
	}
	if st.Mode&unix.S_IFMT != unix.S_IFSOCK {
		return fmt.Errorf("bound path %q is not a socket", h.name)
	}
	h.owned = true
	h.ownedDev = uint64(st.Dev) // #nosec G115 -- device ID is non-negative
	h.ownedIno = st.Ino
	return nil
}

// RemoveOwned unlinks the socket only when it matches the pinned (dev, ino)
// identity under the held parent fd. It quarantines via renameat and verifies
// identity before unlinkat, restoring a raced replacement via linkat.
func (h *HeldSocketParent) RemoveOwned() error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed || h.parentFD < 0 || !h.owned {
		return nil
	}
	// Fast pre-check under the held parent fd avoids touching an obvious replacement.
	var pre unix.Stat_t
	if err := unix.Fstatat(h.parentFD, h.name, &pre, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		if errors.Is(err, unix.ENOENT) {
			return nil
		}
		return err
	}
	if pre.Mode&unix.S_IFMT != unix.S_IFSOCK || uint64(pre.Dev) != h.ownedDev || pre.Ino != h.ownedIno { // #nosec G115 -- device ID is non-negative
		return nil
	}

	parent := &openedParent{fd: h.parentFD, name: h.name}
	quarantine, err := unusedRemoveName(parent)
	if err != nil {
		return err
	}
	if err := unix.Renameat(h.parentFD, h.name, h.parentFD, quarantine); err != nil {
		if errors.Is(err, unix.ENOENT) {
			return nil
		}
		return fmt.Errorf("quarantine socket: %w", err)
	}
	var st unix.Stat_t
	if err := unix.Fstatat(h.parentFD, quarantine, &st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return err
	}
	if st.Mode&unix.S_IFMT != unix.S_IFSOCK || uint64(st.Dev) != h.ownedDev || st.Ino != h.ownedIno { // #nosec G115 -- device ID is non-negative
		// Replaced in the race window: restore without clobbering a newer entry.
		if restoreErr := unix.Linkat(h.parentFD, quarantine, h.parentFD, h.name, 0); restoreErr != nil {
			return fmt.Errorf("restore non-owned entry from %q: %w", quarantine, restoreErr)
		}
		if unlinkErr := unix.Unlinkat(h.parentFD, quarantine, 0); unlinkErr != nil {
			return fmt.Errorf("finish non-owned entry restore: %w", unlinkErr)
		}
		return fsyncFD(h.parentFD)
	}
	if err := unix.Unlinkat(h.parentFD, quarantine, 0); err != nil {
		return fmt.Errorf("unlink owned socket: %w", err)
	}
	return fsyncFD(h.parentFD)
}

// Close releases the held parent directory descriptor.
func (h *HeldSocketParent) Close() error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed {
		return nil
	}
	h.closed = true
	if h.parentFD >= 0 {
		err := unix.Close(h.parentFD)
		h.parentFD = -1
		return err
	}
	return nil
}
