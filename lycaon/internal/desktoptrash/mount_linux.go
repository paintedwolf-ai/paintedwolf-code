//go:build linux

package desktoptrash

import (
	"bufio"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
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

// subvolumeRelocateOps carries injected operations for tests without
// package-wide hooks or replacing the real TreeRemoval path.
type subvolumeRelocateOps struct {
	relocate          func(from, to fseffect.Location, expected string) error
	stageSource       func(from, to fseffect.Location, expected string) error
	afterClone        func()
	afterStage        func()
	beforeEntryUnlink func(rel string)
}

func (o subvolumeRelocateOps) relocateEntry(from, to fseffect.Location, expected string) error {
	if o.relocate != nil {
		return o.relocate(from, to, expected)
	}
	return fseffect.RelocateGuarded(from, to, expected)
}

func (o subvolumeRelocateOps) stageEntry(from, to fseffect.Location, expected string) error {
	if o.stageSource != nil {
		return o.stageSource(from, to, expected)
	}
	return fseffect.RelocateGuarded(from, to, expected)
}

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
	return relocateLinuxEntryWithOps(from, to, identity, subvolumeRelocateOps{})
}

func relocateLinuxEntryWithOps(from, to fseffect.Location, identity string, ops subvolumeRelocateOps) error {
	err := ops.relocateEntry(from, to, identity)
	if !errors.Is(err, unix.EXDEV) {
		return err
	}
	fromParent := filepath.Dir(filepath.Join(from.Root, from.Rel))
	toParent := filepath.Dir(filepath.Join(to.Root, to.Rel))
	if same, mountErr := sameMount(fromParent, toParent); mountErr != nil || !same {
		return err
	}
	return relocateSameMountSubvolumeWithOps(from, to, identity, ops)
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

func cleanupProvenDestination(loc fseffect.Location, expectedID string, entries map[string]fseffect.TreeEntry) {
	if expectedID == "" || len(entries) == 0 {
		return
	}
	_ = (fseffect.TreeRemoval{Entries: entries}).Remove(loc, expectedID)
}

func relocateSameMountSubvolume(from, to fseffect.Location, identity string) error {
	return relocateSameMountSubvolumeWithOps(from, to, identity, subvolumeRelocateOps{})
}

func relocateSameMountSubvolumeWithOps(from, to fseffect.Location, identity string, ops subvolumeRelocateOps) error {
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
	manifest := make(map[string]fseffect.TreeEntry)
	copied, err := cloneSubvolumeEntry(srcRoot, from.Rel, dstRoot, dstTempRel, ".", manifest)
	dstTempID, idErr := fspath.EntryIdentity(dstTempPath)
	if err != nil || idErr != nil {
		cleanupProvenDestination(dstTempLoc, dstTempID, manifest)
		if err != nil {
			return err
		}
		return idErr
	}
	if err := fseffect.SyncDirectory(dstRoot, filepath.Dir(to.Rel)); err != nil {
		cleanupProvenDestination(dstTempLoc, dstTempID, manifest)
		return err
	}
	if err := fseffect.RelocateGuarded(dstTempLoc, to, dstTempID); err != nil {
		cleanupProvenDestination(dstTempLoc, dstTempID, manifest)
		return err
	}
	if ops.afterClone != nil {
		ops.afterClone()
	}
	after, err := fspath.EntryIdentity(fromPath)
	if err != nil || !fspath.SameEntryAcrossRestart(identity, after) {
		cleanupProvenDestination(to, dstTempID, manifest)
		if err != nil {
			return err
		}
		return fseffect.ErrPostcondition
	}
	stagedRel := filepath.Join(filepath.Dir(from.Rel), ".pw-trash-remove-"+uuid.NewString())
	stagedLoc := fseffect.Location{Root: from.Root, Rel: stagedRel}
	stagedPath := filepath.Join(from.Root, stagedRel)
	rollback := func(cause, leftover error) error {
		restored, restoreErr := restoreStagedSubvolumeSource(from, stagedLoc, identity)
		if restored {
			cleanupProvenDestination(to, dstTempID, manifest)
			return errors.Join(cause, restoreErr)
		}
		return fmt.Errorf("%w (%s): %w", leftover, stagedPath, errors.Join(cause, restoreErr))
	}
	if err := ops.stageEntry(from, stagedLoc, identity); err != nil {
		return rollback(err, ErrSubvolumeSourceLeftover)
	}
	if ops.afterStage != nil {
		ops.afterStage()
	}
	stagedIdentity, err := fspath.EntryIdentity(stagedPath)
	if err != nil {
		return rollback(err, ErrSubvolumeSourceLeftover)
	}
	if err := verifyCopiedEntry(srcRoot, copied, stagedRel, true); err != nil {
		return rollback(err, ErrSubvolumeSourceLeftover)
	}
	var copyFailed, preflightPassed bool
	verify := func(rel string, entry fseffect.TreeEntry) error {
		err := verifyDestinationEntry(dstRoot, to.Rel, rel, entry)
		if err != nil {
			copyFailed = true
		}
		return err
	}
	removal := fseffect.TreeRemoval{
		Entries: manifest,
		BeforeFirstUnlink: func() error {
			for rel, entry := range manifest {
				if err := verify(rel, entry); err != nil {
					return err
				}
			}
			preflightPassed = true
			return nil
		},
		VerifyBeforeUnlink: func(rel string, entry fseffect.TreeEntry) error {
			if ops.beforeEntryUnlink != nil {
				ops.beforeEntryUnlink(rel)
			}
			return verify(rel, entry)
		},
	}
	if removeErr := removal.Remove(stagedLoc, stagedIdentity); removeErr != nil {
		if copyFailed {
			// RestoreWith must retain the trash record. Once unlinking
			// begins, either tree may hold the only copy of a file.
			leftover := errors.New("destination copy failed verification, check staged source")
			if !preflightPassed {
				return rollback(removeErr, leftover)
			}
			return fmt.Errorf("%w (%s): %w", leftover, stagedPath, removeErr)
		}
		return fmt.Errorf("%w (%s): %w", ErrSubvolumeSourceCleanupIncomplete, stagedPath, removeErr)
	}
	return nil
}

// A guarded rename can report an error after moving the entry. Only the
// original identity at from makes it safe to clean up the cloned destination.
func restoreStagedSubvolumeSource(from, stagedLoc fseffect.Location, originalIdentity string) (bool, error) {
	fromPath := filepath.Join(from.Root, from.Rel)
	restored := func() bool {
		cur, err := fspath.EntryIdentity(fromPath)
		return err == nil && fspath.SameEntryAcrossRestart(originalIdentity, cur)
	}
	if restored() {
		return true, nil
	}
	stagedID, err := fspath.EntryIdentity(filepath.Join(stagedLoc.Root, stagedLoc.Rel))
	if err != nil || !fspath.SameEntryAcrossRestart(originalIdentity, stagedID) {
		return false, err
	}
	restoreErr := fseffect.RelocateGuarded(stagedLoc, from, stagedID)
	return restored(), restoreErr
}

func verifyDestinationEntry(dstRoot *os.Root, toRel, rel string, entry fseffect.TreeEntry) error {
	dstRel := toRel
	if rel != "." {
		dstRel = filepath.Join(toRel, filepath.FromSlash(rel))
	}
	info, err := dstRoot.Lstat(dstRel)
	if err != nil {
		return fmt.Errorf("destination copy %s missing: %w", dstRel, errors.Join(fseffect.ErrPostcondition, err))
	}
	switch entry.Kind {
	case "dir":
		if !info.IsDir() {
			return fmt.Errorf("destination copy %s is not a directory: %w", dstRel, fseffect.ErrPostcondition)
		}
		return nil
	case "symlink":
		if info.Mode()&os.ModeSymlink == 0 {
			return fmt.Errorf("destination copy %s is not a symlink: %w", dstRel, fseffect.ErrPostcondition)
		}
		link, err := dstRoot.Readlink(dstRel)
		if err != nil {
			return fmt.Errorf("read destination symlink %s: %w", dstRel, errors.Join(fseffect.ErrPostcondition, err))
		}
		if link != entry.Target {
			return fmt.Errorf("destination symlink %s target changed: %w", dstRel, fseffect.ErrPostcondition)
		}
		return nil
	case "file":
		if !info.Mode().IsRegular() || info.Size() != entry.Size {
			return fmt.Errorf("destination file %s changed: %w", dstRel, fseffect.ErrPostcondition)
		}
		f, err := dstRoot.Open(dstRel)
		if err != nil {
			return fmt.Errorf("open destination file %s: %w", dstRel, errors.Join(fseffect.ErrPostcondition, err))
		}
		defer func() { _ = f.Close() }()
		h := sha256.New()
		n, err := io.Copy(h, f)
		if err != nil {
			return fmt.Errorf("read destination file %s: %w", dstRel, errors.Join(fseffect.ErrPostcondition, err))
		}
		if n != entry.Size || hex.EncodeToString(h.Sum(nil)) != entry.SHA256 {
			return fmt.Errorf("destination file %s differs from source: %w", dstRel, fseffect.ErrPostcondition)
		}
		return nil
	default:
		return fseffect.ErrPostcondition
	}
}

func cloneSubvolumeEntry(srcRoot *os.Root, srcRel string, dstRoot *os.Root, dstRel, treeRel string, manifest map[string]fseffect.TreeEntry) (copiedEntry, error) {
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
		manifest[treeRel] = fseffect.TreeEntry{Rel: treeRel, Kind: "symlink", Target: link}
		return snapshotEntry(srcRel, info, link)
	case info.IsDir():
		return cloneSubvolumeDir(srcRoot, srcRel, dstRoot, dstRel, treeRel, info, manifest)
	case info.Mode().IsRegular():
		return cloneSubvolumeFile(srcRoot, srcRel, dstRoot, dstRel, treeRel, info, manifest)
	default:
		return copiedEntry{}, unix.EXDEV
	}
}

func cloneSubvolumeDir(srcRoot *os.Root, srcRel string, dstRoot *os.Root, dstRel, treeRel string, info os.FileInfo, manifest map[string]fseffect.TreeEntry) (copiedEntry, error) {
	entry, err := snapshotEntry(srcRel, info, "")
	if err != nil {
		return copiedEntry{}, err
	}
	if err := dstRoot.Mkdir(dstRel, 0o700); err != nil {
		return copiedEntry{}, err
	}
	manifest[treeRel] = fseffect.TreeEntry{Rel: treeRel, Kind: "dir", Mode: 0o700}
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
		childRel := name
		if treeRel != "." {
			childRel = path.Join(treeRel, name)
		}
		child, err := cloneSubvolumeEntry(srcRoot, filepath.Join(srcRel, name), dstRoot, filepath.Join(dstRel, name), childRel, manifest)
		if err != nil {
			return copiedEntry{}, err
		}
		entry.children = append(entry.children, child)
	}
	if err := syncClonedEntry(dstRoot, dstRel, info); err != nil {
		return copiedEntry{}, err
	}
	manifest[treeRel] = fseffect.TreeEntry{Rel: treeRel, Kind: "dir", Mode: info.Mode().Perm()}
	return entry, nil
}

func cloneSubvolumeFile(srcRoot *os.Root, srcRel string, dstRoot *os.Root, dstRel, treeRel string, info os.FileInfo, manifest map[string]fseffect.TreeEntry) (copiedEntry, error) {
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
	hasher := sha256.New()
	if cloned {
		if _, err := in.Seek(0, io.SeekStart); err != nil {
			return copiedEntry{}, err
		}
		if _, err := io.Copy(hasher, in); err != nil {
			return copiedEntry{}, err
		}
	} else {
		out, err := dstRoot.OpenFile(dstRel, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if err != nil {
			return copiedEntry{}, err
		}
		_, copyErr := io.Copy(out, io.TeeReader(in, hasher))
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
	manifest[treeRel] = fseffect.TreeEntry{
		Rel:    treeRel,
		Kind:   "file",
		Mode:   info.Mode().Perm(),
		Size:   after.size,
		SHA256: hex.EncodeToString(hasher.Sum(nil)),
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
