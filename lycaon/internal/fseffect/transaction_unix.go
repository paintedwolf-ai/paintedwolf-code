//go:build darwin || linux

package fseffect

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sync/atomic"
	"time"

	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/fssync"

	"golang.org/x/sys/unix"
)

var (
	tempNonceSeed    [8]byte
	tempNonceCounter atomic.Uint64
)

func init() {
	_, _ = rand.Read(tempNonceSeed[:])
}

type fdWriter int

func (w fdWriter) Write(p []byte) (int, error) {
	total := 0
	for total < len(p) {
		n, err := unix.Write(int(w), p[total:])
		if n > 0 {
			total += n
		}
		if err != nil {
			if errors.Is(err, unix.EINTR) {
				continue
			}
			return total, err
		}
		if n == 0 {
			return total, io.ErrShortWrite
		}
	}
	return total, nil
}

// OpenWrite opens a target for command redirection without following symlinks.
func OpenWrite(loc Location, appendMode bool, mode os.FileMode) (*os.File, error) {
	parent, err := openParent(loc, true, 0o755)
	if err != nil {
		return nil, err
	}
	defer parent.close()
	flags := unix.O_WRONLY | unix.O_CREAT | unix.O_CLOEXEC | unix.O_NOFOLLOW
	if appendMode {
		flags |= unix.O_APPEND
	} else {
		flags |= unix.O_TRUNC
	}
	fd, err := unix.Openat(parent.fd, parent.name, flags, uint32(mode.Perm()))
	if err != nil {
		if errors.Is(err, unix.ELOOP) {
			return nil, fmt.Errorf("%w: %s", ErrSymlink, parent.name)
		}
		return nil, err
	}
	return os.NewFile(uintptr(fd), filepath.Join(parent.rootPath, parent.rel, parent.name)), nil
}

func openReplacementParent(req ReplaceRequest) (*openedParent, error) {
	parent, err := openParent(req.Location, req.ExpectedParentIdentity == "", req.dirMode())
	if err != nil {
		return nil, err
	}
	if req.ExpectedParentIdentity != "" {
		actual, err := parentDirectoryIdentity(parent)
		if err != nil || actual != req.ExpectedParentIdentity {
			parent.close()
			return nil, ErrPredicateChanged
		}
	}
	return parent, nil
}

func stageReplace(req ReplaceRequest, inject func(stage) error) (*Replacement, Result, error) {
	if req.Source == nil {
		return nil, Result{}, fmt.Errorf("atomic filesystem effect request is incomplete")
	}
	parent, err := openReplacementParent(req)
	if err != nil {
		return nil, Result{}, err
	}
	initialMode := os.FileMode(0o600)
	if !req.PreserveMode && req.Mode != 0 {
		initialMode = contentMode(req.Mode)
	}
	tmpName, tmpFD, held, err := createTempAt(parent, initialMode)
	if err != nil {
		parent.close()
		return nil, Result{}, err
	}
	closed := false
	committed, keptAside := false, false
	cleanup := func() {
		if !closed {
			_ = unix.Close(tmpFD)
		}
		if !committed && !keptAside {
			_ = unix.Unlinkat(parent.fd, tmpName, 0)
		}
		held.retire()
		parent.close()
	}
	ready := false
	defer func() {
		if !ready {
			cleanup()
		}
	}()
	if err := injectAt(inject, stageCreated); err != nil {
		return nil, Result{}, err
	}
	hasher := sha256.New()
	copyBuf := req.CopyBuffer
	if len(copyBuf) == 0 {
		var stackBuf [32 << 10]byte
		copyBuf = stackBuf[:]
	}
	n, err := io.CopyBuffer(io.MultiWriter(fdWriter(tmpFD), hasher), req.Source, copyBuf)
	result := Result{Bytes: n, SHA256: hex.EncodeToString(hasher.Sum(nil))}
	if err != nil {
		return nil, result, fmt.Errorf("write replacement: %w", err)
	}
	var stagedStat unix.Stat_t
	stagedStatOK := inject == nil && unix.Fstat(tmpFD, &stagedStat) == nil
	if err := injectAt(inject, stageWritten); err != nil {
		return nil, result, err
	}
	if req.ReviewStaged != nil {
		if err := req.ReviewStaged(targetAt{parent: parent}, result); err != nil {
			return nil, result, err
		}
	}
	ready = true
	staged := &Replacement{result: result, close: cleanup}
	staged.publish = func() (Result, error) {
		unlock := lockTarget(req.Location)
		defer unlock()
		if req.ReviewStaged != nil || req.ExpectedParentIdentity != "" {
			if err := verifyReviewedParent(req.Location, parent); err != nil {
				if req.ExpectedParentIdentity != "" {
					err = errors.Join(ErrPredicateChanged, err)
				}
				return result, err
			}
		}
		mode, err := req.resolvedMode(targetAt{parent: parent})
		if err != nil {
			return result, err
		}
		targetMode := posixChmodMode(contentMode(mode))
		if !stagedStatOK || uint32(stagedStat.Mode)&0o7777 != targetMode {
			var written unix.Stat_t
			untouched := stagedStatOK && unix.Fstat(tmpFD, &written) == nil && written.Size == stagedStat.Size &&
				written.Mtim == stagedStat.Mtim && written.Ctim == stagedStat.Ctim
			if err := unix.Fchmod(tmpFD, targetMode); err != nil {
				return result, fmt.Errorf("chmod replacement: %w", err)
			}
			stagedStatOK = untouched && unix.Fstat(tmpFD, &stagedStat) == nil
		}
		if err := injectAt(inject, stageModeSet); err != nil {
			return result, err
		}
		if err := fssync.FD(tmpFD); err != nil {
			return result, fmt.Errorf("sync replacement: %w", err)
		}
		if err := injectAt(inject, stageFileSynced); err != nil {
			return result, err
		}
		if err := unix.Close(tmpFD); err != nil {
			return result, fmt.Errorf("close replacement: %w", err)
		}
		closed = true
		if err := injectAt(inject, stageFileClosed); err != nil {
			return result, err
		}
		if req.NoReplace {
			if err := req.precondition(targetAt{parent: parent}, result); err != nil {
				return result, err
			}
		}
		stagingUnchanged := false
		if stagedStatOK {
			var currentStat unix.Stat_t
			if err := unix.Fstatat(parent.fd, tmpName, &currentStat, unix.AT_SYMLINK_NOFOLLOW); err == nil {
				stagingUnchanged = matchesStagedContent(&currentStat, &stagedStat, result.Bytes) &&
					currentStat.Nlink == 1 && currentStat.Ctim == stagedStat.Ctim
			}
		}
		if !stagingUnchanged {
			stagedParent := *parent
			stagedParent.name = tmpName
			if err := verifyTarget(targetAt{parent: &stagedParent}, result, req.CopyBuffer); err != nil {
				return result, fmt.Errorf("staged file changed: %w", err)
			}
		}
		if req.CreateOnly {
			err = renameNoReplace(parent.fd, tmpName, parent.fd, parent.name)
			if exclusiveRenameUnavailable(err) {
				result.Publication, err = createInPlace(parent, tmpName, targetMode, result, req.CopyBuffer, func(fd int) error {
					if err := injectAt(inject, stageCopied); err != nil {
						return err
					}
					return fssync.FD(fd)
				})
			}
			if result.Publication == PublicationIncomplete {
				return result, fmt.Errorf("%s was left incomplete: %w", filepath.Join(parent.rootPath, parent.rel, parent.name), err)
			}
			if err != nil {
				return result, fmt.Errorf("commit replacement: %w", err)
			}
		} else if err := commitStagedFile(parent, tmpName, req, result, inject); err != nil {
			if keptAside = errors.Is(err, errKeptAside); keptAside {
				result.Publication = PublicationUnknown
			}
			return result, err
		}
		committed = true
		result.Publication = PublicationReplaced
		if err := injectAt(inject, stageRenamed); err != nil {
			return result, err
		}
		synced, err := fsyncFD(parent.fd)
		if err != nil {
			return result, fmt.Errorf("sync replacement directory: %w", err)
		}
		if synced {
			result.Publication = PublicationDurable
			if err := injectAt(inject, stageDirSynced); err != nil {
				return result, err
			}
		}
		verifiedFast := false
		if stagingUnchanged {
			var postStat unix.Stat_t
			if err := unix.Fstatat(parent.fd, parent.name, &postStat, unix.AT_SYMLINK_NOFOLLOW); err == nil {
				verifiedFast = matchesStagedContent(&postStat, &stagedStat, result.Bytes)
			}
		}
		if !verifiedFast {
			if err := verifyTarget(targetAt{parent: parent}, result, req.CopyBuffer); err != nil {
				return result, err
			}
		}
		result.Verified = true
		return result, injectAt(inject, stageVerified)
	}
	return staged, result, nil
}

// The rename itself can change ctime. Check it and the link count separately
// while the staged name is still held.
func matchesStagedContent(current, staged *unix.Stat_t, size int64) bool {
	return current.Dev == staged.Dev && current.Ino == staged.Ino &&
		current.Mode == staged.Mode && current.Size == size && current.Mtim == staged.Mtim
}

// commitStagedFile gives the staged file its name. A request that compares what
// it replaces is published by publishCompared, which notices a newer save.
func commitStagedFile(parent *openedParent, tmpName string, req ReplaceRequest, staged Result, inject func(stage) error) error {
	if req.BeforeCommit != nil && !req.NoReplace {
		return publishCompared(parent, tmpName, req.CopyBuffer, func() error {
			if err := req.precondition(targetAt{parent: parent}, staged); err != nil {
				return err
			}
			return injectAt(inject, stageValidated)
		})
	}
	if err := injectAt(inject, stageValidated); err != nil {
		return err
	}
	if !req.NoReplace {
		_, err := renameOver(parent, tmpName)
		return err
	}
	published, err := exchangeExpected(parent, tmpName, Occupant{}, nil)
	if err == nil && !published {
		return ErrDestinationExists
	}
	return err
}

func posixChmodMode(mode os.FileMode) uint32 {
	out := uint32(mode.Perm())
	if mode&os.ModeSticky != 0 {
		out |= unix.S_ISVTX
	}
	return out
}

func verifyReviewedParent(location Location, held *openedParent) error {
	if held.dev != 0 && held.ino != 0 {
		targetPath := held.rootPath
		if held.rel != "" {
			targetPath = filepath.Join(held.rootPath, held.rel)
		}
		var after unix.Stat_t
		if err := unix.Fstatat(unix.AT_FDCWD, targetPath, &after, unix.AT_SYMLINK_NOFOLLOW); err != nil {
			return fmt.Errorf("reviewed directory changed: %w", err)
		}
		if held.dev != deviceID(&after) || held.ino != after.Ino {
			return fmt.Errorf("reviewed directory changed: %s", location.Rel)
		}
		return nil
	}
	current, err := openParent(location, false, 0)
	if err != nil {
		return fmt.Errorf("reviewed directory changed: %w", err)
	}
	defer current.close()
	if held.rootDev != current.rootDev || held.rootIno != current.rootIno {
		return fmt.Errorf("reviewed directory changed: %s", location.Rel)
	}
	var before, after unix.Stat_t
	if err := unix.Fstat(held.fd, &before); err != nil {
		return err
	}
	if err := unix.Fstat(current.fd, &after); err != nil {
		return err
	}
	if before.Dev != after.Dev || before.Ino != after.Ino {
		return fmt.Errorf("reviewed directory changed: %s", location.Rel)
	}
	return nil
}

func parentDirectoryIdentity(parent *openedParent) (string, error) {
	return fspath.EntryIdentityAt(parent.fd, ".")
}

// createTempAt holds the staging name before creating it so no listing sees
// the entry unregistered; the caller retires the hold after the entry is gone.
func createTempAt(parent *openedParent, mode os.FileMode) (string, int, stagingHold, error) {
	directory, err := parentDirectoryIdentity(parent)
	if err != nil {
		return "", -1, stagingHold{}, fmt.Errorf("identify replacement parent: %w", err)
	}
	for attempt := range 64 {
		var nonce [12]byte
		if attempt == 0 {
			copy(nonce[:8], tempNonceSeed[:])
			//nolint:gosec // Wrapping 32-bit counter suffix is intentional for temp-name uniqueness.
			binary.LittleEndian.PutUint32(nonce[8:], uint32(tempNonceCounter.Add(1)))
		} else if _, err := rand.Read(nonce[:]); err != nil {
			return "", -1, stagingHold{}, fmt.Errorf("randomize replacement: %w", err)
		}
		name := "." + parent.name + "." + hex.EncodeToString(nonce[:]) + ".tmp"
		held := holdStaging(directory, name)
		fd, err := unix.Openat(parent.fd, name,
			unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL|unix.O_CLOEXEC|unix.O_NOFOLLOW, uint32(mode.Perm()))
		if err != nil {
			held.abandon()
		}
		if errors.Is(err, unix.EEXIST) {
			continue
		}
		if err != nil {
			return "", -1, stagingHold{}, fmt.Errorf("create replacement: %w", err)
		}
		return name, fd, held, nil
	}
	return "", -1, stagingHold{}, fmt.Errorf("create replacement: exhausted unique names")
}

func verifyTarget(target Target, want Result, buffer []byte) error {
	if ta, ok := target.(targetAt); ok {
		fd, err := unix.Openat(ta.parent.fd, ta.parent.name, unix.O_RDONLY|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
		if err != nil {
			if errors.Is(err, unix.ELOOP) {
				err = fmt.Errorf("%w: %s", ErrSymlink, ta.parent.name)
			}
			return fmt.Errorf("%w: open destination: %w", ErrPostcondition, err)
		}
		defer func() { _ = unix.Close(fd) }()
		buf := buffer
		if len(buf) == 0 {
			var stackBuf [32 << 10]byte
			buf = stackBuf[:]
		}
		if want.Bytes >= 0 && want.Bytes < int64(len(buf)) {
			n, readErr := unix.Read(fd, buf[:want.Bytes+1])
			if readErr == nil && int64(n) == want.Bytes {
				sum := sha256.Sum256(buf[:n])
				if hex.EncodeToString(sum[:]) != want.SHA256 {
					return fmt.Errorf("%w: destination bytes differ", ErrPostcondition)
				}
				return nil
			}
			if readErr != nil && !errors.Is(readErr, unix.EINTR) {
				return fmt.Errorf("%w: read destination: %w", ErrPostcondition, readErr)
			}
			if int64(n) > want.Bytes {
				return fmt.Errorf("%w: destination bytes differ", ErrPostcondition)
			}
			_, _ = unix.Seek(fd, 0, io.SeekStart)
		}
		hasher := sha256.New()
		var total int64
		for {
			n, readErr := unix.Read(fd, buf)
			if errors.Is(readErr, unix.EINTR) {
				continue
			}
			if n > 0 {
				total += int64(n)
				_, _ = hasher.Write(buf[:n])
			}
			if readErr != nil {
				return fmt.Errorf("%w: read destination: %w", ErrPostcondition, readErr)
			}
			if n == 0 {
				break
			}
		}
		if total != want.Bytes || hex.EncodeToString(hasher.Sum(nil)) != want.SHA256 {
			return fmt.Errorf("%w: destination bytes differ", ErrPostcondition)
		}
		return nil
	}
	f, err := target.Open()
	if err != nil {
		return fmt.Errorf("%w: open destination: %w", ErrPostcondition, err)
	}
	defer func() { _ = f.Close() }()
	hasher := sha256.New()
	n, err := io.CopyBuffer(hasher, struct{ io.Reader }{f}, buffer)
	if err != nil {
		return fmt.Errorf("%w: read destination: %w", ErrPostcondition, err)
	}
	if n != want.Bytes || hex.EncodeToString(hasher.Sum(nil)) != want.SHA256 {
		return fmt.Errorf("%w: destination bytes differ", ErrPostcondition)
	}
	return nil
}

// Rename atomically moves a target beneath one verified root.
func Rename(root, fromRel, toRel string) error {
	return renameEntry(root, fromRel, toRel, true, true, "")
}

// RenameNoReplace moves fromRel to toRel under root without replacing an
// existing entry at toRel and without per-entry directory fsync.
func RenameNoReplace(root, fromRel, toRel string) error {
	return renameEntry(root, fromRel, toRel, false, false, "")
}

// RenameGuarded refuses replacement and checks the source through its held parent.
func RenameGuarded(root, fromRel, toRel, expected string) error {
	if expected == "" {
		return ErrPostcondition
	}
	return renameEntry(root, fromRel, toRel, false, true, expected)
}

// RelocateGuarded moves an identified entry between held roots without replacing a destination.
func RelocateGuarded(from, to Location, expected string) error {
	if expected == "" {
		return ErrPostcondition
	}
	return relocateEntry(from, to, false, true, expected)
}

// ReplaceByRelocateGuarded moves an identified entry over a destination.
func ReplaceByRelocateGuarded(from, to Location, expected string) error {
	if expected == "" {
		return ErrPostcondition
	}
	return relocateEntry(from, to, true, true, expected)
}

func renameEntry(root, fromRel, toRel string, replace, syncParents bool, expected string) error {
	return relocateEntry(Location{Root: root, Rel: fromRel}, Location{Root: root, Rel: toRel}, replace, syncParents, expected)
}

func relocateEntry(source, destination Location, replace, syncParents bool, expected string) error {
	sync := syncParentFD
	if !syncParents {
		sync = nil
	}
	return relocateEntryWithSync(source, destination, replace, expected, sync)
}

// relocateEntryWithSync moves an entry and makes both parents durable. A nil
// sync leaves durability to the caller.
func relocateEntryWithSync(source, destination Location, replace bool, expected string, sync func(int) error) error {
	from, err := openParent(source, false, 0)
	if err != nil {
		return err
	}
	defer from.close()
	var to *openedParent
	cleanSrc, srcErr := cleanLocation(source)
	cleanDst, dstErr := cleanLocation(destination)
	if srcErr == nil && dstErr == nil && cleanSrc.Root == cleanDst.Root && filepath.Dir(cleanSrc.Rel) == filepath.Dir(cleanDst.Rel) {
		cp := *from
		cp.name = filepath.Base(cleanDst.Rel)
		to = &cp
	} else {
		to, err = openParent(destination, true, 0o755)
		if err != nil {
			return err
		}
		defer to.close()
	}
	var sourceStat unix.Stat_t
	if err := unix.Fstatat(from.fd, from.name, &sourceStat, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return err
	}
	if expected != "" {
		identity, err := fspath.EntryIdentityAt(from.fd, from.name)
		if err != nil {
			return err
		}
		if !fspath.SameEntryAcrossRestart(expected, identity) {
			return ErrPostcondition
		}
	}
	rename := unix.Renameat
	if !replace {
		rename = renameNoReplace
	}
	if err := rename(from.fd, from.name, to.fd, to.name); err != nil {
		return err
	}
	if sync == nil {
		return nil
	}
	syncErr := sync(from.fd)
	if from.fd != to.fd {
		syncErr = errors.Join(syncErr, sync(to.fd))
	}
	return WithOutcome(Made, afterRename(syncErr))
}

// refuseSymlinkTarget rejects a target entry that is itself a symlink.
func refuseSymlinkTarget(parent *openedParent) error {
	var st unix.Stat_t
	if err := unix.Fstatat(parent.fd, parent.name, &st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return &fs.PathError{Op: "stat effect target", Path: parent.name, Err: err}
	}
	if st.Mode&unix.S_IFMT == unix.S_IFLNK {
		return fmt.Errorf("%w: %s", ErrSymlink, parent.name)
	}
	return nil
}

// UpdateMode applies a guarded permission transition to a held regular file.
func UpdateMode(req ModeUpdateRequest) (ModeUpdateResult, error) {
	unlock := lockTarget(req.Location)
	defer unlock()
	parent, err := openParent(req.Location, false, 0)
	if err != nil {
		return ModeUpdateResult{}, err
	}
	defer parent.close()
	if err := refuseSymlinkTarget(parent); err != nil {
		return ModeUpdateResult{}, err
	}
	f, err := (targetAt{parent: parent}).Open()
	if err != nil {
		return ModeUpdateResult{}, err
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil {
		return ModeUpdateResult{}, err
	}
	if !info.Mode().IsRegular() && !info.IsDir() {
		return ModeUpdateResult{}, &fs.PathError{Op: "chmod effect target", Path: parent.name, Err: unix.EINVAL}
	}
	if req.BeforeCommit != nil {
		if err := req.BeforeCommit(f, info); err != nil {
			return ModeUpdateResult{}, err
		}
	}
	result, appliedMode := resolveModeUpdate(info.Mode(), req.Update)
	if result.After != result.Before {
		if err := f.Chmod(appliedMode); err != nil {
			return ModeUpdateResult{}, &fs.PathError{Op: "chmod effect target", Path: parent.name, Err: err}
		}
	}
	return result, nil
}

// platformChown applies ownership to a target reached without symlink traversal.
func platformChown(loc Location, uid, gid int) error {
	parent, err := openParent(loc, false, 0)
	if err != nil {
		return err
	}
	defer parent.close()
	if err := refuseSymlinkTarget(parent); err != nil {
		return err
	}
	if err := unix.Fchownat(parent.fd, parent.name, uid, gid, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return &fs.PathError{Op: "chown effect target", Path: parent.name, Err: err}
	}
	return nil
}

// platformTimes sets times on a target reached without symlink traversal.
func platformTimes(req TimesRequest) error {
	parent, err := openParent(req.Location, false, 0)
	if err != nil {
		return err
	}
	defer parent.close()
	if err := refuseSymlinkTarget(parent); err != nil {
		return err
	}
	if req.BeforeCommit != nil {
		if err := req.BeforeCommit(targetAt{parent: parent}); err != nil {
			return err
		}
	}
	spec := func(t *time.Time) unix.Timespec {
		if t == nil {
			return unix.Timespec{Nsec: utimeOmit}
		}
		return unix.NsecToTimespec(t.UnixNano())
	}
	times := []unix.Timespec{spec(req.Access), spec(req.Modify)}
	if err := unix.UtimesNanoAt(parent.fd, parent.name, times, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return &fs.PathError{Op: "timestamp effect target", Path: parent.name, Err: err}
	}
	return nil
}
