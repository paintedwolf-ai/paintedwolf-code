//go:build linux

package desktoptrash

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/fileclone"
	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/fssync"
	"golang.org/x/sys/unix"
)

const procSelfMountinfo = "/proc/self/mountinfo"

var relocateGuarded = fseffect.RelocateGuarded
var stageSubvolumeSource = fseffect.RelocateGuarded
var removeSubvolumeSource func(fseffect.Location, string) error
var afterSubvolumeClone func()
var afterSubvolumeStage func()
var beforeSubvolumeFileRemove func(rel string)

func resolveMountDir(dir string) (string, error) {
	resolved, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return "", err
	}
	return filepath.Clean(resolved), nil
}

// sameMount compares VFS mount IDs (STATX_MNT_ID) so bind mounts on the same
// underlying device are treated as distinct mounts while unmounted btrfs
// subvolumes inside a mount stay with their enclosing mount.
func sameMount(dirA, dirB string) (bool, error) {
	idA, okA, err := statxMountID(dirA)
	if err != nil {
		return false, err
	}
	idB, okB, err := statxMountID(dirB)
	if err != nil {
		return false, err
	}
	if okA && okB {
		return idA == idB, nil
	}
	return fspath.SameFilesystem(dirA, dirB)
}

func statxMountID(dir string) (uint64, bool, error) {
	var sx unix.Statx_t
	err := unix.Statx(unix.AT_FDCWD, dir, 0, unix.STATX_MNT_ID, &sx)
	if err != nil {
		if errors.Is(err, unix.ENOSYS) || errors.Is(err, unix.EINVAL) || errors.Is(err, unix.EOPNOTSUPP) {
			return 0, false, nil
		}
		return 0, false, err
	}
	if sx.Mask&unix.STATX_MNT_ID == 0 {
		return 0, false, nil
	}
	return sx.Mnt_id, true, nil
}

func mountPointFromProc(mntID uint64, dir string) (string, bool) {
	file, err := os.Open(procSelfMountinfo)
	if err != nil {
		return "", false
	}
	defer func() { _ = file.Close() }()
	top, ok := findMountPoint(file, mntID)
	if !ok || !isWithinMount(top, dir) {
		return "", false
	}
	topID, hasID, err := statxMountID(top)
	if err != nil || !hasID || topID != mntID {
		return "", false
	}
	return top, true
}

func findMountPoint(r io.Reader, targetMountID uint64) (string, bool) {
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for scanner.Scan() {
		mntID, mountPoint, ok := parseMountinfoLine(scanner.Text())
		if ok && mntID == targetMountID {
			return mountPoint, true
		}
	}
	return "", false
}

func parseMountinfoLine(line string) (uint64, string, bool) {
	fields := strings.Fields(line)
	if len(fields) < 10 {
		return 0, "", false
	}
	sep := -1
	for i := 6; i < len(fields); i++ {
		if fields[i] == "-" {
			sep = i
			break
		}
	}
	if sep < 6 || len(fields) < sep+4 {
		return 0, "", false
	}
	mntID, err := strconv.ParseUint(fields[0], 10, 64)
	if err != nil {
		return 0, "", false
	}
	mountPoint := unescapeMountPath(fields[4])
	if !filepath.IsAbs(mountPoint) {
		return 0, "", false
	}
	return mntID, filepath.Clean(mountPoint), true
}

// unescapeMountPath decodes the 3-digit octal escapes (\040, \011, \012, \134)
// emitted by Linux show_mountinfo for mount paths.
func unescapeMountPath(raw string) string {
	if !strings.ContainsRune(raw, '\\') {
		return raw
	}
	var out strings.Builder
	out.Grow(len(raw))
	for i := 0; i < len(raw); i++ {
		if raw[i] == '\\' && i+3 < len(raw) && raw[i+1] <= '3' && isOctalDigit(raw[i+1]) && isOctalDigit(raw[i+2]) && isOctalDigit(raw[i+3]) {
			b := (raw[i+1]-'0')<<6 | (raw[i+2]-'0')<<3 | (raw[i+3] - '0')
			out.WriteByte(b)
			i += 3
			continue
		}
		out.WriteByte(raw[i])
	}
	return out.String()
}

func isOctalDigit(b byte) bool { return b >= '0' && b <= '7' }

func isWithinMount(top, dir string) bool {
	rel, err := filepath.Rel(top, dir)
	if err != nil {
		return false
	}
	return rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)))
}

// relocateLinuxEntry moves an entry within its mount. Linux btrfs returns EXDEV
// from renameat2 across subvolumes even when both directories share the same
// STATX_MNT_ID mount; in that case we relocate into the destination on the
// same mount and remove the guarded source without crossing mounts.
func relocateLinuxEntry(from, to fseffect.Location, identity string) error {
	err := relocateGuarded(from, to, identity)
	if !errors.Is(err, unix.EXDEV) {
		return err
	}
	fromParent := filepath.Dir(filepath.Join(from.Root, from.Rel))
	toParent := filepath.Dir(filepath.Join(to.Root, to.Rel))
	if same, mountErr := sameMount(fromParent, toParent); mountErr != nil || !same {
		return err
	}
	return relocateSameMountSubvolume(from, to, identity)
}

type copiedEntry struct {
	rel      string
	kind     os.FileMode
	dev      uint64
	ino      uint64
	size     int64
	mtimSec  int64
	mtimNs   int64
	ctimSec  int64
	ctimNs   int64
	link     string
	children []copiedEntry
}

func snapshotEntry(rel string, info os.FileInfo, link string) (copiedEntry, error) {
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return copiedEntry{}, fseffect.ErrPostcondition
	}
	return copiedEntry{
		rel:     rel,
		kind:    info.Mode() & os.ModeType,
		dev:     uint64(st.Dev),
		ino:     st.Ino,
		size:    st.Size,
		mtimSec: st.Mtim.Sec,
		mtimNs:  st.Mtim.Nsec,
		ctimSec: st.Ctim.Sec,
		ctimNs:  st.Ctim.Nsec,
		link:    link,
	}, nil
}

func sameSnapshot(a, b copiedEntry, allowRootCtimeChange bool) bool {
	if a.kind != b.kind || a.dev != b.dev || a.ino != b.ino {
		return false
	}
	switch a.kind {
	case 0:
		if a.size != b.size || a.mtimSec != b.mtimSec || a.mtimNs != b.mtimNs {
			return false
		}
		return allowRootCtimeChange || (a.ctimSec == b.ctimSec && a.ctimNs == b.ctimNs)
	case os.ModeSymlink:
		if a.link != b.link {
			return false
		}
		return allowRootCtimeChange || (a.ctimSec == b.ctimSec && a.ctimNs == b.ctimNs)
	default:
		return true
	}
}

func cleanupProvenDestination(loc fseffect.Location, expectedID string) {
	if expectedID == "" {
		return
	}
	_ = fseffect.RemoveTreeGuarded(loc, expectedID)
}

func relocateSameMountSubvolume(from, to fseffect.Location, identity string) error {
	fromPath := filepath.Join(from.Root, from.Rel)
	current, err := fspath.EntryIdentity(fromPath)
	if err != nil {
		return err
	}
	if !fspath.SameEntryAcrossRestart(identity, current) {
		return fseffect.ErrPostcondition
	}
	srcRoot, err := os.OpenRoot(from.Root)
	if err != nil {
		return err
	}
	defer func() { _ = srcRoot.Close() }()
	dstRoot, err := os.OpenRoot(to.Root)
	if err != nil {
		return err
	}
	defer func() { _ = dstRoot.Close() }()
	if _, statErr := dstRoot.Lstat(to.Rel); statErr == nil {
		return os.ErrExist
	}
	dstTempRel := filepath.Join(filepath.Dir(to.Rel), ".pw-trash-dest-"+uuid.NewString())
	dstTempLoc := fseffect.Location{Root: to.Root, Rel: dstTempRel}
	dstTempPath := filepath.Join(to.Root, dstTempRel)
	copied, err := cloneSubvolumeEntry(srcRoot, from.Rel, dstRoot, dstTempRel)
	dstTempID, idErr := fspath.EntryIdentity(dstTempPath)
	if err != nil || idErr != nil {
		cleanupProvenDestination(dstTempLoc, dstTempID)
		if err != nil {
			return err
		}
		return idErr
	}
	if err := fseffect.SyncDirectory(dstRoot, filepath.Dir(to.Rel)); err != nil {
		cleanupProvenDestination(dstTempLoc, dstTempID)
		return err
	}
	if err := fseffect.RelocateGuarded(dstTempLoc, to, dstTempID); err != nil {
		cleanupProvenDestination(dstTempLoc, dstTempID)
		return err
	}
	if afterSubvolumeClone != nil {
		afterSubvolumeClone()
	}
	after, err := fspath.EntryIdentity(fromPath)
	if err != nil || !fspath.SameEntryAcrossRestart(identity, after) {
		cleanupProvenDestination(to, dstTempID)
		if err != nil {
			return err
		}
		return fseffect.ErrPostcondition
	}
	stagedRel := filepath.Join(filepath.Dir(from.Rel), ".pw-trash-remove-"+uuid.NewString())
	stagedLoc := fseffect.Location{Root: from.Root, Rel: stagedRel}
	stagedPath := filepath.Join(from.Root, stagedRel)
	if err := stageSubvolumeSource(from, stagedLoc, identity); err != nil {
		return rollbackStagedSubvolumeSource(from, to, dstTempID, stagedLoc, identity, err)
	}
	if afterSubvolumeStage != nil {
		afterSubvolumeStage()
	}
	stagedIdentity, err := fspath.EntryIdentity(stagedPath)
	if err != nil {
		return rollbackStagedSubvolumeSource(from, to, dstTempID, stagedLoc, identity, err)
	}
	if err := verifyCopiedEntry(srcRoot, copied, stagedRel, true); err != nil {
		return rollbackStagedSubvolumeSource(from, to, dstTempID, stagedLoc, identity, err)
	}
	var removeErr error
	if removeSubvolumeSource != nil {
		removeErr = removeSubvolumeSource(stagedLoc, stagedIdentity)
	} else {
		removeErr = removeVerifiedSubvolumeTree(srcRoot, dstRoot, copied, stagedRel, to.Rel)
	}
	if removeErr != nil {
		return fmt.Errorf("%w (%s): %w", ErrSubvolumeSourceCleanupIncomplete, stagedPath, removeErr)
	}
	return nil
}

// rollbackStagedSubvolumeSource deletes the cloned destination only when the
// original entry is confirmed back at from with its original identity, and only
// if the destination still holds our proven copy (dstIdentity).
// Otherwise it attempts a non-replacing rename back from stagedLoc; if that
// cannot restore from, the destination copy is preserved and an error naming
// the private staged path is returned.
func rollbackStagedSubvolumeSource(from, to fseffect.Location, dstIdentity string, stagedLoc fseffect.Location, originalIdentity string, cause error) error {
	fromPath := filepath.Join(from.Root, from.Rel)
	stagedPath := filepath.Join(stagedLoc.Root, stagedLoc.Rel)
	if cur, err := fspath.EntryIdentity(fromPath); err == nil && fspath.SameEntryAcrossRestart(originalIdentity, cur) {
		cleanupProvenDestination(to, dstIdentity)
		return cause
	}
	stagedID, stagedIDErr := fspath.EntryIdentity(stagedPath)
	if stagedIDErr == nil && fspath.SameEntryAcrossRestart(originalIdentity, stagedID) {
		restoreErr := fseffect.RelocateGuarded(stagedLoc, from, stagedID)
		if cur, err := fspath.EntryIdentity(fromPath); err == nil && fspath.SameEntryAcrossRestart(originalIdentity, cur) {
			cleanupProvenDestination(to, dstIdentity)
			return errors.Join(cause, restoreErr)
		}
		return fmt.Errorf("%w (%s): %w", ErrSubvolumeSourceLeftover, stagedPath, errors.Join(cause, restoreErr))
	}
	return fmt.Errorf("%w (%s): %w", ErrSubvolumeSourceLeftover, stagedPath, errors.Join(cause, stagedIDErr))
}

func removeVerifiedSubvolumeTree(srcRoot, dstRoot *os.Root, want copiedEntry, actualRel, dstRel string) error {
	switch want.kind {
	case os.ModeDir:
		info, err := srcRoot.Lstat(actualRel)
		if err != nil {
			return err
		}
		got, err := snapshotEntry(actualRel, info, "")
		if err != nil || got.kind != os.ModeDir || got.dev != want.dev || got.ino != want.ino {
			return fseffect.ErrPostcondition
		}
		if info.Mode().Perm()&0o200 == 0 {
			if err := srcRoot.Chmod(actualRel, info.Mode().Perm()|0o700); err != nil {
				return err
			}
		}
		dir, err := srcRoot.Open(actualRel)
		if err != nil {
			return err
		}
		names, readErr := dir.Readdirnames(-1)
		if err := errors.Join(readErr, dir.Close()); err != nil {
			return err
		}
		sort.Strings(names)
		if len(names) != len(want.children) {
			return fseffect.ErrPostcondition
		}
		for i, child := range want.children {
			name := filepath.Base(child.rel)
			if names[i] != name {
				return fseffect.ErrPostcondition
			}
			if err := removeVerifiedSubvolumeTree(srcRoot, dstRoot, child, filepath.Join(actualRel, name), filepath.Join(dstRel, name)); err != nil {
				return err
			}
		}
		return srcRoot.Remove(actualRel)
	case os.ModeSymlink:
		info, err := srcRoot.Lstat(actualRel)
		if err != nil {
			return err
		}
		link, err := srcRoot.Readlink(actualRel)
		if err != nil {
			return err
		}
		got, err := snapshotEntry(actualRel, info, link)
		if err != nil || got.kind != os.ModeSymlink || got.dev != want.dev || got.ino != want.ino || got.link != want.link {
			return fseffect.ErrPostcondition
		}
		return srcRoot.Remove(actualRel)
	case 0:
		if beforeSubvolumeFileRemove != nil {
			beforeSubvolumeFileRemove(actualRel)
		}
		srcFile, err := srcRoot.Open(actualRel)
		if err != nil {
			return err
		}
		defer func() { _ = srcFile.Close() }()
		info, err := srcFile.Stat()
		if err != nil {
			return err
		}
		got, err := snapshotEntry(actualRel, info, "")
		if err != nil || !sameSnapshot(want, got, true) {
			return fmt.Errorf("source file %s changed before removal: %w", actualRel, fseffect.ErrPostcondition)
		}
		dstFile, err := dstRoot.Open(dstRel)
		if err != nil {
			return err
		}
		equal, eqErr := readersEqual(srcFile, dstFile)
		_ = dstFile.Close()
		if eqErr != nil {
			return eqErr
		}
		if !equal {
			return fmt.Errorf("source file %s differs from destination copy: %w", actualRel, fseffect.ErrPostcondition)
		}
		if err := srcRoot.Remove(actualRel); err != nil {
			return err
		}
		afterInfo, err := srcFile.Stat()
		if err == nil {
			afterSnap, snapErr := snapshotEntry(actualRel, afterInfo, "")
			if snapErr != nil || !sameSnapshot(want, afterSnap, true) {
				if _, seekErr := srcFile.Seek(0, io.SeekStart); seekErr == nil {
					if out, openErr := srcRoot.OpenFile(actualRel, os.O_WRONLY|os.O_CREATE|os.O_EXCL, info.Mode().Perm()); openErr == nil {
						_, _ = io.Copy(out, srcFile)
						_ = out.Close()
					}
				}
				return fmt.Errorf("source file %s changed during removal: %w", actualRel, fseffect.ErrPostcondition)
			}
		}
		return nil
	default:
		return fseffect.ErrPostcondition
	}
}

func readersEqual(a, b io.Reader) (bool, error) {
	bufA := make([]byte, 32*1024)
	bufB := make([]byte, 32*1024)
	for {
		nA, errA := io.ReadFull(a, bufA)
		nB, errB := io.ReadFull(b, bufB)
		if nA != nB || !bytes.Equal(bufA[:nA], bufB[:nB]) {
			return false, nil
		}
		if (errA == io.EOF || errA == io.ErrUnexpectedEOF) && (errB == io.EOF || errB == io.ErrUnexpectedEOF) {
			return true, nil
		}
		if errA != nil && errA != io.EOF && errA != io.ErrUnexpectedEOF {
			return false, errA
		}
		if errB != nil && errB != io.EOF && errB != io.ErrUnexpectedEOF {
			return false, errB
		}
		if errA != nil || errB != nil {
			return false, nil
		}
	}
}

func cloneSubvolumeEntry(srcRoot *os.Root, srcRel string, dstRoot *os.Root, dstRel string) (copiedEntry, error) {
	info, err := srcRoot.Lstat(srcRel)
	if err != nil {
		return copiedEntry{}, err
	}
	switch {
	case info.Mode()&os.ModeSymlink != 0:
		link, err := srcRoot.Readlink(srcRel)
		if err != nil {
			return copiedEntry{}, err
		}
		if err := dstRoot.Symlink(link, dstRel); err != nil {
			return copiedEntry{}, err
		}
		return snapshotEntry(srcRel, info, link)
	case info.IsDir():
		return cloneSubvolumeDir(srcRoot, srcRel, dstRoot, dstRel, info)
	case info.Mode().IsRegular():
		return cloneSubvolumeFile(srcRoot, srcRel, dstRoot, dstRel, info)
	default:
		return copiedEntry{}, unix.EXDEV
	}
}

func cloneSubvolumeDir(srcRoot *os.Root, srcRel string, dstRoot *os.Root, dstRel string, info os.FileInfo) (copiedEntry, error) {
	entry, err := snapshotEntry(srcRel, info, "")
	if err != nil {
		return copiedEntry{}, err
	}
	if err := dstRoot.Mkdir(dstRel, 0o700); err != nil {
		return copiedEntry{}, err
	}
	srcDir, err := srcRoot.Open(srcRel)
	if err != nil {
		return copiedEntry{}, err
	}
	names, readErr := srcDir.Readdirnames(-1)
	if err := errors.Join(readErr, srcDir.Close()); err != nil {
		return copiedEntry{}, err
	}
	sort.Strings(names)
	entry.children = make([]copiedEntry, 0, len(names))
	for _, name := range names {
		child, err := cloneSubvolumeEntry(srcRoot, filepath.Join(srcRel, name), dstRoot, filepath.Join(dstRel, name))
		if err != nil {
			return copiedEntry{}, err
		}
		entry.children = append(entry.children, child)
	}
	if err := syncClonedEntry(dstRoot, dstRel, info); err != nil {
		return copiedEntry{}, err
	}
	return entry, nil
}

func cloneSubvolumeFile(srcRoot *os.Root, srcRel string, dstRoot *os.Root, dstRel string, info os.FileInfo) (copiedEntry, error) {
	in, err := srcRoot.Open(srcRel)
	if err != nil {
		return copiedEntry{}, err
	}
	defer func() { _ = in.Close() }()
	beforeInfo, err := in.Stat()
	if err != nil {
		return copiedEntry{}, err
	}
	before, err := snapshotEntry(srcRel, beforeInfo, "")
	if err != nil {
		return copiedEntry{}, err
	}
	cloned, err := fileclone.CloneInto(in, dstRoot, dstRel)
	if err != nil {
		return copiedEntry{}, err
	}
	if !cloned {
		out, err := dstRoot.OpenFile(dstRel, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if err != nil {
			return copiedEntry{}, err
		}
		_, copyErr := io.Copy(out, in)
		if err := errors.Join(copyErr, out.Close()); err != nil {
			return copiedEntry{}, err
		}
	}
	afterInfo, err := in.Stat()
	if err != nil {
		return copiedEntry{}, err
	}
	after, err := snapshotEntry(srcRel, afterInfo, "")
	if err != nil {
		return copiedEntry{}, err
	}
	if !sameSnapshot(before, after, false) {
		return copiedEntry{}, fseffect.ErrPostcondition
	}
	if err := syncClonedEntry(dstRoot, dstRel, info); err != nil {
		return copiedEntry{}, err
	}
	return after, nil
}

func verifyCopiedEntry(srcRoot *os.Root, want copiedEntry, actualRel string, isRoot bool) error {
	info, err := srcRoot.Lstat(actualRel)
	if err != nil {
		return fseffect.ErrPostcondition
	}
	var link string
	if info.Mode()&os.ModeSymlink != 0 {
		link, err = srcRoot.Readlink(actualRel)
		if err != nil {
			return fseffect.ErrPostcondition
		}
	}
	got, err := snapshotEntry(actualRel, info, link)
	if err != nil || !sameSnapshot(want, got, isRoot) {
		return fseffect.ErrPostcondition
	}
	if want.kind != os.ModeDir {
		return nil
	}
	dir, err := srcRoot.Open(actualRel)
	if err != nil {
		return fseffect.ErrPostcondition
	}
	names, readErr := dir.Readdirnames(-1)
	if err := errors.Join(readErr, dir.Close()); err != nil {
		return fseffect.ErrPostcondition
	}
	sort.Strings(names)
	if len(names) != len(want.children) {
		return fseffect.ErrPostcondition
	}
	for i, child := range want.children {
		name := filepath.Base(child.rel)
		if names[i] != name {
			return fseffect.ErrPostcondition
		}
		if err := verifyCopiedEntry(srcRoot, child, filepath.Join(actualRel, name), false); err != nil {
			return err
		}
	}
	return nil
}

func syncClonedEntry(dstRoot *os.Root, dstRel string, info os.FileInfo) error {
	f, err := dstRoot.Open(dstRel)
	if err != nil {
		return err
	}
	err = dstRoot.Chtimes(dstRel, time.Now(), info.ModTime())
	if err == nil {
		err = f.Chmod(info.Mode())
	}
	if err == nil {
		err = fssync.File(f)
	}
	return errors.Join(err, f.Close())
}
