//go:build linux

package unixsocket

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

	"github.com/lycaon/lycaon/internal/fssync"
	"golang.org/x/sys/unix"
)

// ErrUnixSocketOwnershipUnsupported reports that held-parent atomic Unix socket
// ownership is unavailable on the current platform.
var ErrUnixSocketOwnershipUnsupported = errors.New("held-parent atomic unix socket ownership requires Linux /proc/self/fd bind support")

// SocketBindHooks provides deterministic synchronization points for testing
// parent directory mutation, failed identity proof, and concurrent replacement.
type SocketBindHooks struct {
	BeforeBind    func()
	BeforeProof   func(stageFD int, entryName string)
	BeforePublish func()
}

// HeldSocketParent pins a Unix socket's parent directory descriptor across
// pre-bind validation, protected 0700 staging bind via /proc/self/fd,
// cryptographic identity proof, atomic no-overwrite linkat publication, and
// protected-directory RENAME_NOREPLACE quarantine removal.
//
// Platform constraint: kernel-resolved held-parent Unix socket binding and
// RENAME_NOREPLACE quarantine are Linux-specific; non-Linux hosts explicitly
// decline Unix domain socket listeners while preserving TCP loopback listeners.
type HeldSocketParent struct {
	mu               sync.Mutex
	parentFD         int
	name             string
	owned            bool
	ownedDev         uint64
	ownedIno         uint64
	closed           bool
	beforeQuarantine func() // test-only synchronization hook for race coverage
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

// ListenUnix creates a private 0700 staging directory under the held parent fd,
// binds the Unix listener through /proc/self/fd/<stageFD>/s, proves listener
// ownership via a 16-byte nonce handshake BEFORE recording (dev, ino), and
// atomically publishes to the target name via linkat without overwriting.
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

	stageDirName, stageFD, err := createProtectedStageDir(parentFD)
	if err != nil {
		return nil, err
	}
	closeStageFD := func() error {
		if stageFD < 0 {
			return nil
		}
		cErr := unix.Close(stageFD)
		stageFD = -1
		return cErr
	}

	const stageEntry = "s"
	bindPath := fmt.Sprintf("/proc/self/fd/%d/%s", stageFD, stageEntry)

	var lc net.ListenConfig
	ln, err := lc.Listen(ctx, "unix", bindPath)
	if err != nil {
		cErr := closeStageFD()
		rmErr := unix.Unlinkat(parentFD, stageDirName, unix.AT_REMOVEDIR)
		return nil, errors.Join(fmt.Errorf("listen unix in protected stage dir: %w", err), cErr, rmErr)
	}
	if ul, ok := ln.(*net.UnixListener); ok {
		// Disable stdlib name-based unlink so Close never removes a replaced occupant.
		ul.SetUnlinkOnClose(false)
	}

	if hook.BeforeProof != nil {
		hook.BeforeProof(stageFD, stageEntry)
	}

	// Prove listener identity BEFORE recording (dev, ino). If proof fails, never
	// delete an unproven occupant in stageFD; only close the listener and attempt
	// to remove the staging directory if empty.
	if err := verifyUnixListenerIdentity(ctx, ln, bindPath); err != nil {
		lnErr := ln.Close()
		cErr := closeStageFD()
		rmDirErr := unix.Unlinkat(parentFD, stageDirName, unix.AT_REMOVEDIR)
		if errors.Is(rmDirErr, unix.ENOTEMPTY) || errors.Is(rmDirErr, unix.EEXIST) {
			rmDirErr = nil
		}
		return nil, errors.Join(fmt.Errorf("verify unix listener identity: %w", err), lnErr, cErr, rmDirErr)
	}

	// Only after identity proof succeeds, record the proven (dev, ino) inside stageFD.
	var st unix.Stat_t
	if err := unix.Fstatat(stageFD, stageEntry, &st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		lnErr := ln.Close()
		cErr := closeStageFD()
		return nil, errors.Join(fmt.Errorf("stat proven staged socket: %w", err), lnErr, cErr)
	}
	if st.Mode&unix.S_IFMT != unix.S_IFSOCK {
		lnErr := ln.Close()
		cErr := closeStageFD()
		return nil, errors.Join(errors.New("staged entry is not a socket after proof"), lnErr, cErr)
	}
	dev := uint64(st.Dev) // #nosec G115 -- device ID is non-negative
	ino := st.Ino

	cleanupProvenStage := func() error {
		unlinkErr := unlinkIfIdentityMatches(stageFD, stageEntry, dev, ino, nil)
		cErr := closeStageFD()
		rmDirErr := unix.Unlinkat(parentFD, stageDirName, unix.AT_REMOVEDIR)
		return errors.Join(unlinkErr, cErr, rmDirErr)
	}

	if hook.BeforePublish != nil {
		hook.BeforePublish()
	}

	// Atomically publish without ever overwriting a concurrent occupant.
	if err := unix.Linkat(stageFD, stageEntry, parentFD, targetName, 0); err != nil {
		lnErr := ln.Close()
		stageErr := cleanupProvenStage()
		if errors.Is(err, unix.EEXIST) {
			return nil, errors.Join(fmt.Errorf("socket path %q already exists: %w", targetName, os.ErrExist), lnErr, stageErr)
		}
		return nil, errors.Join(fmt.Errorf("publish socket %q: %w", targetName, err), lnErr, stageErr)
	}

	// Remove the staging link and private staging dir, then fsync parentFD.
	if err := cleanupProvenStage(); err != nil {
		lnErr := ln.Close()
		rbErr := unlinkIfIdentityMatches(parentFD, targetName, dev, ino, nil)
		return nil, errors.Join(fmt.Errorf("cleanup socket staging: %w", err), lnErr, rbErr)
	}
	if err := fssync.FD(parentFD); err != nil {
		lnErr := ln.Close()
		rbErr := unlinkIfIdentityMatches(parentFD, targetName, dev, ino, nil)
		return nil, errors.Join(fmt.Errorf("fsync socket parent: %w", err), lnErr, rbErr)
	}

	h.mu.Lock()
	h.owned = true
	h.ownedDev = dev
	h.ownedIno = ino
	h.mu.Unlock()
	return ln, nil
}

func createProtectedStageDir(parentFD int) (string, int, error) {
	for range 64 {
		var nonce [6]byte
		if _, err := rand.Read(nonce[:]); err != nil {
			return "", -1, fmt.Errorf("randomize stage dir name: %w", err)
		}
		name := ".s-" + hex.EncodeToString(nonce[:])
		if err := unix.Mkdirat(parentFD, name, 0o700); err != nil {
			if errors.Is(err, unix.EEXIST) {
				continue
			}
			return "", -1, fmt.Errorf("create socket stage dir: %w", err)
		}
		fd, err := unix.Openat(parentFD, name, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
		if err != nil {
			rmErr := unix.Unlinkat(parentFD, name, unix.AT_REMOVEDIR)
			return "", -1, errors.Join(fmt.Errorf("open socket stage dir: %w", err), rmErr)
		}
		var st unix.Stat_t
		if err := unix.Fstat(fd, &st); err != nil {
			cErr := unix.Close(fd)
			rmErr := unix.Unlinkat(parentFD, name, unix.AT_REMOVEDIR)
			return "", -1, errors.Join(fmt.Errorf("stat socket stage dir: %w", err), cErr, rmErr)
		}
		if st.Mode&unix.S_IFMT != unix.S_IFDIR || st.Mode&0o777 != 0o700 || st.Uid != uint32(os.Geteuid()) { // #nosec G115 -- Geteuid is non-negative on Linux
			cErr := unix.Close(fd)
			return "", -1, errors.Join(errors.New("socket stage dir ownership or permissions unverified"), cErr)
		}
		return name, fd, nil
	}
	return "", -1, errors.New("exhausted unique socket stage dir names")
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

func unlinkIfIdentityMatches(parentFD int, name string, dev, ino uint64, beforeQuarantine func()) error {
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
	if beforeQuarantine != nil {
		beforeQuarantine()
	}

	qDirName, qFD, err := createProtectedStageDir(parentFD)
	if err != nil {
		return err
	}
	closeQDir := func(removeDir bool) error {
		cErr := unix.Close(qFD)
		var rmErr error
		if removeDir {
			rmErr = unix.Unlinkat(parentFD, qDirName, unix.AT_REMOVEDIR)
		}
		return errors.Join(cErr, rmErr)
	}

	const qEntry = "q"
	// Move into the protected 0700 quarantine directory without overwriting any entry.
	if err := unix.Renameat2(parentFD, name, qFD, qEntry, unix.RENAME_NOREPLACE); err != nil {
		cleanupErr := closeQDir(true)
		if errors.Is(err, unix.ENOENT) {
			return cleanupErr
		}
		return errors.Join(fmt.Errorf("quarantine socket: %w", err), cleanupErr)
	}

	var st unix.Stat_t
	if err := unix.Fstatat(qFD, qEntry, &st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		cErr := closeQDir(false)
		return errors.Join(fmt.Errorf("stat quarantined socket: %w", err), cErr)
	}
	if st.Mode&unix.S_IFMT != unix.S_IFSOCK || uint64(st.Dev) != dev || st.Ino != ino { // #nosec G115 -- device ID is non-negative
		// Replaced in the race window (including by a directory): restore without
		// overwriting any newer occupant via RENAME_NOREPLACE.
		if restoreErr := unix.Renameat2(qFD, qEntry, parentFD, name, unix.RENAME_NOREPLACE); restoreErr != nil {
			cErr := closeQDir(false)
			return errors.Join(fmt.Errorf("restore non-owned entry from %q: %w", qDirName, restoreErr), cErr)
		}
		cleanupErr := closeQDir(true)
		syncErr := fssync.FD(parentFD)
		return errors.Join(cleanupErr, syncErr)
	}

	unlinkErr := unix.Unlinkat(qFD, qEntry, 0)
	cleanupErr := closeQDir(unlinkErr == nil)
	syncErr := fssync.FD(parentFD)
	if unlinkErr != nil {
		return errors.Join(fmt.Errorf("unlink owned socket: %w", unlinkErr), cleanupErr, syncErr)
	}
	return errors.Join(cleanupErr, syncErr)
}

// RemoveOwned unlinks the socket only when it matches the pinned (dev, ino)
// identity under the held parent fd. It moves the entry into a fresh protected
// 0700 quarantine directory with RENAME_NOREPLACE, verifies identity there, and
// restores any raced replacement (including directories) with RENAME_NOREPLACE.
func (h *HeldSocketParent) RemoveOwned() error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed || h.parentFD < 0 || !h.owned {
		return nil
	}
	return unlinkIfIdentityMatches(h.parentFD, h.name, h.ownedDev, h.ownedIno, h.beforeQuarantine)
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
