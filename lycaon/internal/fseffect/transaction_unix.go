//go:build darwin || linux

package fseffect

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"time"

	"github.com/lycaon/lycaon/internal/fspath"

	"golang.org/x/sys/unix"
)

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

type unixStagedReplacement struct {
	req          ReplaceRequest
	inject       func(stage) error
	parent       *openedParent
	tmpName      string
	tmpFD        int
	held         stagingHold
	closed       bool
	keep         bool // The staged name holds nothing, or another program's file.
	result       Result
	stagedStat   unix.Stat_t
	stagedStatOK bool
}

func (r *unixStagedReplacement) cleanup() {
	if !r.closed {
		_ = unix.Close(r.tmpFD)
	}
	if !r.keep {
		_ = unix.Unlinkat(r.parent.fd, r.tmpName, 0)
	}
	r.held.retire()
	r.parent.close()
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
		initialMode = chmodMode(req.Mode)
	}
	tmpName, tmpFD, held, err := createTempAt(parent, initialMode)
	if err != nil {
		parent.close()
		return nil, Result{}, err
	}
	r := &unixStagedReplacement{
		req:     req,
		inject:  inject,
		parent:  parent,
		tmpName: tmpName,
		tmpFD:   tmpFD,
		held:    held,
	}
	ready := false
	defer func() {
		if !ready {
			r.cleanup()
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
	r.result = Result{Bytes: n, SHA256: hex.EncodeToString(hasher.Sum(nil))}
	if err != nil {
		return nil, r.result, fmt.Errorf("write replacement: %w", err)
	}
	r.stagedStatOK = inject == nil && unix.Fstat(tmpFD, &r.stagedStat) == nil
	if err := injectAt(inject, stageWritten); err != nil {
		return nil, r.result, err
	}
	if req.ReviewStaged != nil {
		if err := req.ReviewStaged(targetAt{parent: parent}, r.result); err != nil {
			return nil, r.result, err
		}
	}
	ready = true
	return &Replacement{result: r.result, close: r.cleanup, publish: r.publish}, r.result, nil
}

func (r *unixStagedReplacement) publish() (Result, error) {
	unlock := lockTarget(r.req.Location)
	defer unlock()
	result := r.result
	if r.req.ReviewStaged != nil || r.req.ExpectedParentIdentity != "" {
		if err := verifyReviewedParent(r.req.Location, r.parent); err != nil {
			if r.req.ExpectedParentIdentity != "" {
				err = errors.Join(ErrPredicateChanged, err)
			}
			return result, err
		}
	}
	mode, err := r.req.resolvedMode(targetAt{parent: r.parent})
	if err != nil {
		return result, err
	}
	targetMode := posixChmodMode(chmodMode(mode))
	if !r.stagedStatOK || uint32(r.stagedStat.Mode)&0o7777 != targetMode {
		var written unix.Stat_t
		untouched := r.stagedStatOK && unix.Fstat(r.tmpFD, &written) == nil && written.Size == r.stagedStat.Size &&
			written.Mtim == r.stagedStat.Mtim && written.Ctim == r.stagedStat.Ctim
		if err := unix.Fchmod(r.tmpFD, targetMode); err != nil {
			return result, fmt.Errorf("chmod replacement: %w", err)
		}
		r.stagedStatOK = untouched && unix.Fstat(r.tmpFD, &r.stagedStat) == nil
	}
	if err := injectAt(r.inject, stageModeSet); err != nil {
		return result, err
	}
	if err := fsyncFD(r.tmpFD); err != nil {
		return result, fmt.Errorf("sync replacement: %w", err)
	}
	if err := injectAt(r.inject, stageFileSynced); err != nil {
		return result, err
	}
	if err := unix.Close(r.tmpFD); err != nil {
		return result, fmt.Errorf("close replacement: %w", err)
	}
	r.closed = true
	if err := injectAt(r.inject, stageFileClosed); err != nil {
		return result, err
	}
	var noted entryNote
	if r.req.BeforeCommit != nil && !r.req.CreateOnly {
		// Noted before the comparison, so that a save during it is a change too.
		if noted, err = noteEntry(r.parent.fd, r.parent.name); err != nil {
			return result, err
		}
	}
	if err := r.req.precondition(targetAt{parent: r.parent}, result); err != nil {
		return result, err
	}
	if err := injectAt(r.inject, stageValidated); err != nil {
		return result, err
	}
	stagingUnchanged := false
	if r.stagedStatOK {
		var currentStat unix.Stat_t
		if err := unix.Fstatat(r.parent.fd, r.tmpName, &currentStat, unix.AT_SYMLINK_NOFOLLOW); err == nil {
			stagingUnchanged = currentStat.Dev == r.stagedStat.Dev &&
				currentStat.Ino == r.stagedStat.Ino &&
				currentStat.Mode == r.stagedStat.Mode &&
				currentStat.Nlink == 1 &&
				currentStat.Size == result.Bytes &&
				currentStat.Mtim == r.stagedStat.Mtim &&
				currentStat.Ctim == r.stagedStat.Ctim
		}
	}
	if !stagingUnchanged {
		stagedParent := *r.parent
		stagedParent.name = r.tmpName
		if err := verifyTarget(targetAt{parent: &stagedParent}, result, r.req.CopyBuffer); err != nil {
			return result, fmt.Errorf("staged file changed: %w", err)
		}
	}
	switch {
	case r.req.CreateOnly || r.req.BeforeCommit != nil && !noted.present:
		err = renameNoReplace(r.parent.fd, r.tmpName, r.parent.fd, r.parent.name)
		if exclusiveRenameUnavailable(err) {
			result.Publication, err = createInPlace(&openedParent{fd: r.parent.fd, name: r.tmpName}, r.parent, r.req.CopyBuffer, func(_, out int, digest string) error {
				if digest != result.SHA256 {
					return fmt.Errorf("%w: staged bytes changed", ErrPostcondition)
				}
				if err := unix.Fchmod(out, targetMode); err != nil {
					return err
				}
				if err := injectAt(r.inject, stageCopied); err != nil {
					return err
				}
				return fsyncFD(out)
			})
		}
		if errors.Is(err, os.ErrExist) && !r.req.CreateOnly {
			err = errors.Join(ErrPredicateChanged, err)
		}
	case r.req.BeforeCommit != nil && noted.stat.Mode&unix.S_IFMT != unix.S_IFDIR:
		result.Publication, r.keep, err = replaceNoted(r.parent, r.tmpName, noted, r.held, r.inject)
	default:
		err = unix.Renameat(r.parent.fd, r.tmpName, r.parent.fd, r.parent.name)
	}
	if result.Publication == PublicationIncomplete {
		return result, fmt.Errorf("%s was left incomplete: %w", filepath.Join(r.parent.rootPath, r.parent.rel, r.parent.name), err)
	}
	if err != nil {
		return result, fmt.Errorf("commit replacement: %w", err)
	}
	r.keep = true
	result.Publication = PublicationReplaced
	if err := injectAt(r.inject, stageRenamed); err != nil {
		return result, err
	}
	if err := fsyncFD(r.parent.fd); err != nil {
		return result, fmt.Errorf("sync replacement directory: %w", err)
	}
	result.Publication = PublicationDurable
	if err := injectAt(r.inject, stageDirSynced); err != nil {
		return result, err
	}
	verifiedFast := false
	if stagingUnchanged {
		var postStat unix.Stat_t
		if err := unix.Fstatat(r.parent.fd, r.parent.name, &postStat, unix.AT_SYMLINK_NOFOLLOW); err == nil {
			verifiedFast = postStat.Dev == r.stagedStat.Dev &&
				postStat.Ino == r.stagedStat.Ino &&
				postStat.Mode == r.stagedStat.Mode &&
				postStat.Size == result.Bytes &&
				postStat.Mtim == r.stagedStat.Mtim
		}
	}
	if !verifiedFast {
		if err := verifyTarget(targetAt{parent: r.parent}, result, r.req.CopyBuffer); err != nil {
			return result, err
		}
	}
	result.Publication = PublicationVerified
	return result, injectAt(r.inject, stageVerified)
}

func posixChmodMode(mode os.FileMode) uint32 {
	out := uint32(mode.Perm())
	if mode&os.ModeSetuid != 0 {
		out |= unix.S_ISUID
	}
	if mode&os.ModeSetgid != 0 {
		out |= unix.S_ISGID
	}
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
	for range 64 {
		name := StagedName(parent.name)
		held, err := holdStaging(parent.folder(), directory, name, parent.name, false)
		if err != nil {
			return "", -1, stagingHold{}, err
		}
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
	return renameEntry(root, fromRel, toRel, true, "")
}

// MoveToFree moves a target to a free name. A taken name returns os.ErrExist.
func MoveToFree(from, to Location) error {
	return relocateEntry(from, to, false, "")
}

// RenameGuarded refuses replacement and checks the source through its held parent.
func RenameGuarded(root, fromRel, toRel, expected string) error {
	if expected == "" {
		return ErrPostcondition
	}
	return renameEntry(root, fromRel, toRel, false, expected)
}

// RelocateGuarded moves an identified entry between held roots without replacing a destination.
func RelocateGuarded(from, to Location, expected string) error {
	if expected == "" {
		return ErrPostcondition
	}
	return relocateEntry(from, to, false, expected)
}

// ReplaceByRelocateGuarded moves an identified entry over a destination.
func ReplaceByRelocateGuarded(from, to Location, expected string) error {
	if expected == "" {
		return ErrPostcondition
	}
	return relocateEntry(from, to, true, expected)
}

func renameEntry(root, fromRel, toRel string, replace bool, expected string) error {
	return relocateEntry(Location{Root: root, Rel: fromRel}, Location{Root: root, Rel: toRel}, replace, expected)
}

func relocateEntry(source, destination Location, replace bool, expected string) error {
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
	if replace {
		err = unix.Renameat(from.fd, from.name, to.fd, to.name)
	} else {
		err = moveToFreeName(from, to, expected != "")
	}
	if err != nil {
		return err
	}
	if err := fsyncFD(from.fd); err != nil {
		return err
	}
	if from.fd != to.fd {
		return fsyncFD(to.fd)
	}
	return nil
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
