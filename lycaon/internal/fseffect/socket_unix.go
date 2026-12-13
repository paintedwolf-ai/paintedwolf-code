//go:build darwin || linux

package fseffect

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"sync"
	"time"

	"golang.org/x/sys/unix"
)

// ErrUnixSocketOwnershipUnsupported reports that held-parent atomic Unix socket
// ownership is unavailable on the current platform.
var ErrUnixSocketOwnershipUnsupported = errors.New("held-parent atomic unix socket ownership is unavailable on this platform")

// SocketBindHooks provides deterministic synchronization points for testing
// parent directory mutation and concurrent replacement during socket binding.
type SocketBindHooks struct {
	BeforeBind    func()
	BeforePublish func()
}

// HeldSocketParent pins a Unix socket's parent directory descriptor across
// pre-bind validation, held-parent bind + identity proof, atomic no-overwrite
// publication, and TOCTOU-free quarantine removal.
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

// ListenUnix binds a Unix domain socket through the held parent directory fd,
// proves the listener's own identity via a self-dial nonce handshake, and
// atomically publishes it at the target name with linkat (failing with EEXIST
// without clobbering any concurrent occupant).
func (h *HeldSocketParent) ListenUnix(ctx context.Context, hooks ...SocketBindHooks) (net.Listener, error) {
	var hook SocketBindHooks
	if len(hooks) > 0 {
		hook = hooks[0]
	}
	if hook.BeforeBind != nil {
		hook.BeforeBind()
	}

	h.mu.Lock()
	if h.closed || h.parentFD < 0 {
		h.mu.Unlock()
		return nil, errors.New("socket parent closed")
	}
	parentFD := h.parentFD
	targetName := h.name
	h.mu.Unlock()

	tempName, err := unusedSocketTempName(parentFD)
	if err != nil {
		return nil, err
	}
	bindPath, err := socketBindPath(parentFD, tempName)
	if err != nil {
		return nil, fmt.Errorf("resolve held socket bind path: %w", err)
	}

	var lc net.ListenConfig
	ln, err := lc.Listen(ctx, "unix", bindPath)
	if err != nil {
		return nil, fmt.Errorf("listen unix in held parent: %w", err)
	}
	if ul, ok := ln.(*net.UnixListener); ok {
		// Disable stdlib name-based unlink so Close never removes a replaced occupant.
		ul.SetUnlinkOnClose(false)
	}

	var st unix.Stat_t
	if err := unix.Fstatat(parentFD, tempName, &st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		_ = ln.Close()
		return nil, fmt.Errorf("verify bound socket in held parent: %w", err)
	}
	if st.Mode&unix.S_IFMT != unix.S_IFSOCK {
		_ = ln.Close()
		return nil, fmt.Errorf("bound temp entry %q is not a socket", tempName)
	}
	dev := uint64(st.Dev) // #nosec G115 -- device ID is non-negative
	ino := st.Ino

	cleanupTemp := func() error {
		return unlinkIfIdentityMatches(parentFD, tempName, dev, ino)
	}

	if err := verifyUnixListenerIdentity(ctx, ln, bindPath); err != nil {
		_ = ln.Close()
		return nil, errors.Join(fmt.Errorf("verify unix listener identity: %w", err), cleanupTemp())
	}

	if hook.BeforePublish != nil {
		hook.BeforePublish()
	}

	// Atomically publish without ever overwriting a concurrent occupant.
	if err := unix.Linkat(parentFD, tempName, parentFD, targetName, 0); err != nil {
		_ = ln.Close()
		tempErr := cleanupTemp()
		if errors.Is(err, unix.EEXIST) {
			return nil, errors.Join(fmt.Errorf("socket path %q already exists: %w", targetName, os.ErrExist), tempErr)
		}
		return nil, errors.Join(fmt.Errorf("publish socket %q: %w", targetName, err), tempErr)
	}

	// Remove the temporary staging alias and fsync parent directory.
	if err := cleanupTemp(); err != nil {
		_ = ln.Close()
		_ = unlinkIfIdentityMatches(parentFD, targetName, dev, ino)
		return nil, fmt.Errorf("unlink temp socket alias: %w", err)
	}
	if err := fsyncFD(parentFD); err != nil {
		_ = ln.Close()
		_ = unlinkIfIdentityMatches(parentFD, targetName, dev, ino)
		return nil, fmt.Errorf("fsync socket parent: %w", err)
	}

	h.mu.Lock()
	h.owned = true
	h.ownedDev = dev
	h.ownedIno = ino
	h.mu.Unlock()
	return ln, nil
}

func unusedSocketTempName(parentFD int) (string, error) {
	for range 64 {
		var nonce [6]byte
		if _, err := rand.Read(nonce[:]); err != nil {
			return "", fmt.Errorf("randomize temp socket name: %w", err)
		}
		name := ".s-" + hex.EncodeToString(nonce[:]) + ".tmp"
		var st unix.Stat_t
		err := unix.Fstatat(parentFD, name, &st, unix.AT_SYMLINK_NOFOLLOW)
		if errors.Is(err, unix.ENOENT) {
			return name, nil
		}
		if err != nil {
			return "", fmt.Errorf("inspect temp socket name: %w", err)
		}
	}
	return "", errors.New("exhausted unique temp socket names")
}

func verifyUnixListenerIdentity(ctx context.Context, ln net.Listener, bindPath string) error {
	var nonce [16]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return err
	}
	if ul, ok := ln.(*net.UnixListener); ok {
		if err := ul.SetDeadline(time.Now().Add(2 * time.Second)); err != nil {
			return err
		}
		defer func() { _ = ul.SetDeadline(time.Time{}) }()
	}

	dialErrCh := make(chan error, 1)
	go func() {
		dialer := &net.Dialer{Timeout: 2 * time.Second}
		conn, err := dialer.DialContext(ctx, "unix", bindPath)
		if err != nil {
			dialErrCh <- err
			return
		}
		_, wErr := conn.Write(nonce[:])
		cErr := conn.Close()
		dialErrCh <- errors.Join(wErr, cErr)
	}()

	srvConn, err := ln.Accept()
	if err != nil {
		return errors.Join(err, <-dialErrCh)
	}
	_ = srvConn.SetReadDeadline(time.Now().Add(2 * time.Second))
	got := make([]byte, len(nonce))
	_, readErr := io.ReadFull(srvConn, got)
	_ = srvConn.Close()
	dialErr := <-dialErrCh
	if readErr != nil || dialErr != nil {
		return errors.Join(readErr, dialErr)
	}
	if !bytes.Equal(got, nonce[:]) {
		return errors.New("unix listener identity probe mismatch")
	}
	return nil
}

func unlinkIfIdentityMatches(parentFD int, name string, dev, ino uint64) error {
	var pre unix.Stat_t
	if err := unix.Fstatat(parentFD, name, &pre, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		if errors.Is(err, unix.ENOENT) {
			return nil
		}
		return err
	}
	if pre.Mode&unix.S_IFMT != unix.S_IFSOCK || uint64(pre.Dev) != dev || pre.Ino != ino { // #nosec G115 -- device ID is non-negative
		return nil
	}
	parent := &openedParent{fd: parentFD, name: name}
	quarantine, err := unusedRemoveName(parent)
	if err != nil {
		return err
	}
	if err := unix.Renameat(parentFD, name, parentFD, quarantine); err != nil {
		if errors.Is(err, unix.ENOENT) {
			return nil
		}
		return fmt.Errorf("quarantine socket: %w", err)
	}
	var st unix.Stat_t
	if err := unix.Fstatat(parentFD, quarantine, &st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return err
	}
	if st.Mode&unix.S_IFMT != unix.S_IFSOCK || uint64(st.Dev) != dev || st.Ino != ino { // #nosec G115 -- device ID is non-negative
		if restoreErr := unix.Linkat(parentFD, quarantine, parentFD, name, 0); restoreErr != nil {
			return fmt.Errorf("restore non-owned entry from %q: %w", quarantine, restoreErr)
		}
		if unlinkErr := unix.Unlinkat(parentFD, quarantine, 0); unlinkErr != nil {
			return fmt.Errorf("finish non-owned entry restore: %w", unlinkErr)
		}
		return fsyncFD(parentFD)
	}
	if err := unix.Unlinkat(parentFD, quarantine, 0); err != nil {
		return fmt.Errorf("unlink owned socket: %w", err)
	}
	return fsyncFD(parentFD)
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
	return unlinkIfIdentityMatches(h.parentFD, h.name, h.ownedDev, h.ownedIno)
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
