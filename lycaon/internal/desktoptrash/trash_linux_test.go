//go:build linux

package desktoptrash

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"golang.org/x/sys/unix"

	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestLinuxTrashMetadataAndRecovery(t *testing.T) {
	root := t.TempDir()
	t.Setenv("XDG_DATA_HOME", root)
	name := "space and\nnewline"
	path := filepath.Join(root, name)
	if err := os.WriteFile(path, []byte("kept"), 0600); err != nil {
		testutil.FailErr(t, "seed native Trash file", err)
	}
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := Move(canceled, path); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled move = %v, want cancellation", err)
	}
	if body, err := os.ReadFile(path); err != nil || string(body) != "kept" {
		t.Fatalf("canceled move changed source: %q, %v", body, err)
	}
	if _, err := os.Stat(filepath.Join(root, "Trash")); !os.IsNotExist(err) {
		t.Fatalf("canceled move created Trash: %v", err)
	}
	receipt, err := Move(t.Context(), path)
	if err != nil {
		testutil.FailErr(t, "move file to native Trash", err)
	}
	metadata, err := os.ReadFile(receipt.Metadata)
	if err != nil {
		testutil.FailErr(t, "read native Trash metadata", err)
	}
	if !strings.Contains(string(metadata), "Path="+encodeTrashPath(path)+"\n") {
		t.Fatalf("incorrect metadata: %q", metadata)
	}
	destination := fseffect.Location{Root: root, Rel: name}
	if err := RestoreWith(canceled, receipt, destination, nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled restoration = %v, want cancellation", err)
	}
	tampered := receipt
	tampered.Identity += "-different-entry"
	if err := RestoreWith(t.Context(), tampered, destination, nil); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("changed receipt identity = %v, want unavailable", err)
	}
	testutil.FailErr(t, "occupy restoration destination", os.WriteFile(path, []byte("new entry"), 0600))
	if err := RestoreWith(t.Context(), receipt, destination, nil); err == nil {
		t.Fatal("restoration overwrote an occupied destination")
	}
	if body, err := os.ReadFile(path); err != nil || string(body) != "new entry" {
		t.Fatalf("refused restoration changed destination: %q, %v", body, err)
	}
	if body, err := os.ReadFile(receipt.Path); err != nil || string(body) != "kept" {
		t.Fatalf("refused restorations changed Trash entry: %q, %v", body, err)
	}
	if info, err := os.ReadFile(receipt.Metadata); err != nil || string(info) != string(metadata) {
		t.Fatalf("refused restorations changed recovery metadata: %q, %v", info, err)
	}
	testutil.FailErr(t, "release restoration destination", os.Remove(path))
	if err := RestoreWith(t.Context(), receipt, destination, nil); err != nil {
		testutil.FailErr(t, "restore native Trash receipt", err)
	}
	if _, err := os.Stat(receipt.Metadata); !os.IsNotExist(err) {
		t.Fatalf("native metadata remains: %v", err)
	}
	body, err := os.ReadFile(path)
	if err != nil || string(body) != "kept" {
		t.Fatalf("restored contents = %q, %v", body, err)
	}
	if err := RestoreWith(t.Context(), receipt, destination, nil); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("consumed receipt = %v, want unavailable", err)
	}
	if body, err := os.ReadFile(path); err != nil || string(body) != "kept" {
		t.Fatalf("receipt replay changed restored contents: %q, %v", body, err)
	}
}

func TestLinuxTrashPathEncodingKeepsSeparators(t *testing.T) {
	got := encodeTrashPath("/home/user/My Docs/ünïcode #1%/plan?.txt")
	want := "/home/user/My%20Docs/%C3%BCn%C3%AFcode%20%231%25/plan%3F.txt"
	if got != want {
		t.Fatalf("encoded path = %q, want %q", got, want)
	}
	if got := encodeTrashPath("relative/dir name/file"); got != "relative/dir%20name/file" {
		t.Fatalf("relative path encoding = %q", got)
	}
}

func TestLinuxTrashRejectsUnsafeDirectories(t *testing.T) {
	for _, mode := range []string{"symlink", "public"} {
		t.Run(mode, func(t *testing.T) {
			root := t.TempDir()
			t.Setenv("XDG_DATA_HOME", root)
			trash := filepath.Join(root, "Trash")
			if mode == "symlink" {
				if err := os.Symlink(t.TempDir(), trash); err != nil {
					testutil.FailErr(t, "create unsafe symlink fixture", err)
				}
			} else {
				if err := os.Mkdir(trash, 0700); err != nil {
					testutil.FailErr(t, "create Trash fixture", err)
				}
				if err := os.Chmod(trash, 0755); err != nil {
					testutil.FailErr(t, "make Trash fixture public", err)
				}
			}
			path := filepath.Join(root, "original")
			if err := os.WriteFile(path, []byte("kept"), 0600); err != nil {
				testutil.FailErr(t, "seed original file", err)
			}
			if _, err := Move(t.Context(), path); err == nil {
				t.Fatal("unsafe Trash accepted")
			}
			body, err := os.ReadFile(path)
			if err != nil || string(body) != "kept" {
				t.Fatalf("source changed: %q, %v", body, err)
			}
		})
	}
}

func TestLinuxTrashReportsPermissionFailureWithoutMoving(t *testing.T) {
	if os.Getuid() == 0 {
		t.Fatal("permission fixtures require an unprivileged user")
	}
	root := t.TempDir()
	locked := filepath.Join(root, "locked")
	testutil.FailErr(t, "create read-only data home", os.Mkdir(locked, 0500))
	t.Cleanup(func() { _ = os.Chmod(locked, 0700) })
	t.Setenv("XDG_DATA_HOME", locked)
	path := filepath.Join(root, "original")
	testutil.FailErr(t, "seed original file", os.WriteFile(path, []byte("kept"), 0600))
	receipt, err := Move(t.Context(), path)
	if !errors.Is(err, os.ErrPermission) {
		t.Fatalf("read-only Trash home = %v, want a permission error", err)
	}
	if receipt.Path != "" {
		t.Fatalf("failed move returned a recovery location: %+v", receipt)
	}
	if body, err := os.ReadFile(path); err != nil || string(body) != "kept" {
		t.Fatalf("failed move changed source: %q, %v", body, err)
	}
	if entries, err := os.ReadDir(locked); err != nil || len(entries) != 0 {
		t.Fatalf("failed move wrote into the read-only home: %v, %v", entries, err)
	}
}

func TestLinuxVolumeTrashDirectoryFollowsStickyAdministration(t *testing.T) {
	top := t.TempDir()
	uid := fmt.Sprint(os.Getuid())
	if got := volumeTrashDir(top); got != filepath.Join(top, ".Trash-"+uid) {
		t.Fatalf("missing shared Trash selected %q", got)
	}
	shared := filepath.Join(top, ".Trash")
	testutil.FailErr(t, "create plain shared directory", os.Mkdir(shared, 0777))
	if got := volumeTrashDir(top); got != filepath.Join(top, ".Trash-"+uid) {
		t.Fatalf("non-sticky shared Trash selected %q", got)
	}
	testutil.FailErr(t, "mark shared directory sticky", os.Chmod(shared, 0777|os.ModeSticky))
	if got := volumeTrashDir(top); got != filepath.Join(shared, uid) {
		t.Fatalf("sticky shared Trash selected %q", got)
	}
	testutil.FailErr(t, "replace shared directory with a symlink", os.RemoveAll(shared))
	testutil.FailErr(t, "create symlink fixture", os.Symlink(t.TempDir(), shared))
	if got := volumeTrashDir(top); got != filepath.Join(top, ".Trash-"+uid) {
		t.Fatalf("symlinked shared Trash selected %q", got)
	}
}

func TestLinuxVolumeTrashFallsBackWhenSharedTrashIsUnusable(t *testing.T) {
	if os.Getuid() == 0 {
		t.Fatal("permission fixtures require an unprivileged user")
	}
	uid := fmt.Sprint(os.Getuid())
	top := t.TempDir()
	shared := filepath.Join(top, ".Trash")
	testutil.FailErr(t, "create read-only sticky shared directory", os.Mkdir(shared, 0755))
	testutil.FailErr(t, "mark shared directory read-only and sticky", os.Chmod(shared, 0555|os.ModeSticky))
	t.Cleanup(func() { _ = os.Chmod(shared, 0755) })
	if got := volumeTrashDir(top); got != filepath.Join(top, ".Trash-"+uid) {
		t.Fatalf("unwritable shared Trash selected %q", got)
	}
	if _, err := os.Lstat(filepath.Join(shared, uid)); !os.IsNotExist(err) {
		t.Fatalf("unwritable shared Trash gained a per-user directory: %v", err)
	}

	other := t.TempDir()
	shared = filepath.Join(other, ".Trash")
	testutil.FailErr(t, "create sticky shared directory", os.Mkdir(shared, 0777))
	testutil.FailErr(t, "mark shared directory sticky", os.Chmod(shared, 0777|os.ModeSticky))
	testutil.FailErr(t, "create exposed per-user directory", os.Mkdir(filepath.Join(shared, uid), 0700))
	testutil.FailErr(t, "expose per-user directory", os.Chmod(filepath.Join(shared, uid), 0755))
	if got := volumeTrashDir(other); got != filepath.Join(other, ".Trash-"+uid) {
		t.Fatalf("unsafe per-user directory selected %q", got)
	}
}

// Entries on another filesystem than the data home stay on their own volume
// with a relative recorded path, and recovery moves them back without copying.
func TestLinuxTrashKeepsOtherVolumesInPlace(t *testing.T) {
	home := t.TempDir()
	t.Setenv("XDG_DATA_HOME", home)
	volume, err := os.MkdirTemp("/dev/shm", "paintedwolf-trash-") //nolint:usetesting // The entry must be on a separate filesystem.
	testutil.FailErr(t, "create separate-volume fixture", err)
	t.Cleanup(func() { _ = os.RemoveAll(volume) })
	if same, err := fspath.SameFilesystem(volume, home); err != nil || same {
		t.Fatalf("fixture is not on a separate filesystem: same=%t err=%v", same, err)
	}
	top, err := volumeTop(filepath.Join(volume, "entry"))
	testutil.FailErr(t, "resolve volume top", err)
	trash := volumeTrashDir(top)
	_, preErr := os.Lstat(trash)
	createdTrash := os.IsNotExist(preErr)
	path := filepath.Join(volume, "nested dir", "entry ü.txt")
	testutil.FailErr(t, "create nested directory", os.MkdirAll(filepath.Dir(path), 0700))
	testutil.FailErr(t, "seed volume entry", os.WriteFile(path, []byte("kept"), 0600))
	before, err := fspath.EntryIdentity(path)
	testutil.FailErr(t, "record entry identity", err)
	receipt, err := Move(t.Context(), path)
	testutil.FailErr(t, "trash entry on another volume", err)
	t.Cleanup(func() {
		_ = os.Remove(receipt.Path)
		_ = os.Remove(receipt.Metadata)
		if createdTrash {
			_ = os.Remove(filepath.Join(trash, "files"))
			_ = os.Remove(filepath.Join(trash, "info"))
			_ = os.Remove(trash)
		}
	})
	if filepath.Dir(receipt.Path) != filepath.Join(trash, "files") {
		t.Fatalf("entry left its volume: %q", receipt.Path)
	}
	if receipt.Identity != before {
		t.Fatalf("trash copied instead of moving: %q != %q", receipt.Identity, before)
	}
	metadata, err := os.ReadFile(receipt.Metadata)
	testutil.FailErr(t, "read volume metadata", err)
	relative, err := filepath.Rel(top, path)
	testutil.FailErr(t, "compute relative origin", err)
	if !strings.Contains(string(metadata), "Path="+encodeTrashPath(relative)+"\n") {
		t.Fatalf("volume metadata = %q, want relative path %q", metadata, relative)
	}
	if _, err := os.Stat(filepath.Join(home, "Trash")); !os.IsNotExist(err) {
		t.Fatalf("home Trash was created for another volume: %v", err)
	}
	testutil.FailErr(t, "restore volume entry", RestoreWith(t.Context(), receipt, fseffect.Location{Root: volume, Rel: filepath.Join("nested dir", "entry ü.txt")}, nil))
	after, err := fspath.EntryIdentity(path)
	testutil.FailErr(t, "inspect restored entry", err)
	if after != before {
		t.Fatal("restoration replaced the entry instead of moving it back")
	}
	if _, err := os.Stat(receipt.Metadata); !os.IsNotExist(err) {
		t.Fatalf("volume metadata remains after restoration: %v", err)
	}
}

func TestLinuxTrashPreservesMaximumLengthName(t *testing.T) {
	root := t.TempDir()
	t.Setenv("XDG_DATA_HOME", "relative-data-home")
	t.Setenv("HOME", root)
	name := strings.Repeat("x", 255)
	path := filepath.Join(root, name)
	testutil.FailErr(t, "create maximum length file", os.WriteFile(path, []byte("kept"), 0600))
	receipt, err := Move(t.Context(), path)
	testutil.FailErr(t, "trash maximum length file", err)
	if filepath.Dir(receipt.Path) != filepath.Join(root, ".local", "share", "Trash", "files") {
		t.Fatalf("relative XDG data home did not fall back to HOME: %q", receipt.Path)
	}
	testutil.FailErr(t, "restore original name", RestoreWith(t.Context(), receipt, fseffect.Location{Root: root, Rel: name}, nil))
	body, err := os.ReadFile(path)
	testutil.FailErr(t, "read restored file", err)
	if string(body) != "kept" {
		t.Fatal("recovery lost contents")
	}
	t.Setenv("HOME", "")
	if _, err := Move(t.Context(), path); err == nil {
		t.Fatal("Trash accepted relative XDG data home without a home directory")
	}
	if body, err := os.ReadFile(path); err != nil || string(body) != "kept" {
		t.Fatalf("unavailable Trash changed source: %q, %v", body, err)
	}
}

func TestLinuxMountinfoParsing(t *testing.T) {
	fixture := strings.Join([]string{
		"short line",
		"10 1 0:1 / / rw no_separator_here",
		"badid 1 0:1 / / rw - ext4 /dev/sda1 rw",
		"12 1 0:1 / relative/mount rw - ext4 /dev/sda1 rw",
		"39 1 0:32 /root / rw,relatime shared:1 - btrfs /dev/vda3 rw,subvol=/root",
		"53 39 0:32 /home /home rw,relatime shared:2 master:1 - btrfs /dev/vda3 rw,subvol=/home",
		`88 53 0:32 / /run/media/u/My\040Disk\011Tab\012NL\134BS\999 rw - btrfs /dev/sdb1 rw`,
	}, "\n")
	for _, tc := range []struct {
		id   uint64
		want string
		ok   bool
	}{
		{39, "/", true}, {53, "/home", true}, {88, "/run/media/u/My Disk\tTab\nNL\\BS\\999", true}, {999, "", false},
	} {
		if got, ok := findMountPoint(strings.NewReader(fixture), tc.id); ok != tc.ok || got != tc.want {
			t.Fatalf("findMountPoint(%d) = (%q, %v), want (%q, %v)", tc.id, got, ok, tc.want, tc.ok)
		}
	}
	if !isWithinMount("/home", "/home/user/subvol") || isWithinMount("/home/user", "/home") {
		t.Fatal("unexpected isWithinMount boundary result")
	}
	if top, err := volumeTopWalk(t.TempDir()); err != nil || !filepath.IsAbs(top) {
		t.Fatalf("volumeTopWalk = %q, %v", top, err)
	}
}

func TestLinuxTrashSameMountSubvolumeRelocation(t *testing.T) {
	root := t.TempDir()
	t.Setenv("XDG_DATA_HOME", root)
	ops := subvolumeRelocateOps{
		relocate: func(_, to fseffect.Location, _ string) error {
			if dir := filepath.Dir(to.Rel); dir != "." {
				_, _ = fseffect.MkdirAll(fseffect.Location{Root: to.Root, Rel: dir}, 0o700)
			}
			return unix.EXDEV
		},
	}
	subvol := filepath.Join(root, "subvol", "tree")
	testutil.FailErr(t, "create subvolume tree", os.MkdirAll(filepath.Join(subvol, "nested"), 0o700))
	testutil.FailErr(t, "seed regular file", os.WriteFile(filepath.Join(subvol, "nested", "item.txt"), []byte("subvol-data"), 0o600))
	testutil.FailErr(t, "seed symlink", os.Symlink("nested/item.txt", filepath.Join(subvol, "link")))
	receipt, err := platformMoveWithOps(subvol, ops)
	testutil.FailErr(t, "trash tree across subvolume boundary", err)
	receipt.Identity, err = fspath.EntryIdentity(receipt.Path)
	testutil.FailErr(t, "identify trashed subvolume tree", err)
	if filepath.Dir(receipt.Path) != filepath.Join(root, "Trash", "files") {
		t.Fatalf("subvolume item did not use enclosing mount Trash: %q", receipt.Path)
	}
	dest := fseffect.Location{Root: filepath.Join(root, "subvol"), Rel: "tree"}
	testutil.FailErr(t, "occupy destination", os.WriteFile(subvol, []byte("occupied"), 0o600))
	if err := restoreEntryWithOps(receipt, dest, ops); !errors.Is(err, os.ErrExist) {
		t.Fatalf("occupied restore = %v, want ErrExist", err)
	}
	testutil.FailErr(t, "clear occupied destination", os.Remove(subvol))
	testutil.FailErr(t, "restore tree across subvolume boundary", restoreEntryWithOps(receipt, dest, ops))
	if body, err := os.ReadFile(filepath.Join(subvol, "nested", "item.txt")); err != nil || string(body) != "subvol-data" {
		t.Fatalf("restored file = %q, %v", body, err)
	}
	if link, err := os.Readlink(filepath.Join(subvol, "link")); err != nil || link != "nested/item.txt" {
		t.Fatalf("restored symlink = %q, %v", link, err)
	}
}

func TestLinuxTrashBindMountBoundary(t *testing.T) {
	if os.Getenv("PW_LINUX_TRASH_MOUNTNS_CHILD") == "1" {
		root := os.Getenv("PW_LINUX_TRASH_MOUNTNS_ROOT")
		home, src, mnt := filepath.Join(root, "home"), filepath.Join(root, "src"), filepath.Join(root, "bind mount")
		testutil.FailErr(t, "create dirs", errors.Join(os.MkdirAll(filepath.Join(src, "nested"), 0o700), os.MkdirAll(home, 0o700), os.MkdirAll(mnt, 0o700)))
		testutil.FailErr(t, "bind mount", syscall.Mount(src, mnt, "", syscall.MS_BIND, ""))
		t.Setenv("XDG_DATA_HOME", home)
		if sameDev, err := fspath.SameFilesystem(mnt, home); err != nil || !sameDev {
			t.Fatalf("expected same st_dev for bind mount: same=%v err=%v", sameDev, err)
		}
		if sameMnt, err := sameMount(mnt, home); err != nil || sameMnt {
			t.Fatalf("expected distinct mount IDs for bind mount: same=%v err=%v", sameMnt, err)
		}
		path := filepath.Join(mnt, "nested", "item.txt")
		testutil.FailErr(t, "seed bind mount file", os.WriteFile(path, []byte("bound"), 0o600))
		receipt, err := Move(t.Context(), path)
		testutil.FailErr(t, "trash file on bind mount", err)
		if want := filepath.Join(mnt, fmt.Sprintf(".Trash-%d", os.Getuid()), "files"); filepath.Dir(receipt.Path) != want {
			t.Fatalf("bind mount trash path = %q, want under %q", receipt.Path, want)
		}
		testutil.FailErr(t, "restore file on bind mount", RestoreWith(t.Context(), receipt, fseffect.Location{Root: mnt, Rel: filepath.Join("nested", "item.txt")}, nil))
		return
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestLinuxTrashBindMountBoundary$")
	cmd.Env = append(os.Environ(), "PW_LINUX_TRASH_MOUNTNS_CHILD=1", "PW_LINUX_TRASH_MOUNTNS_ROOT="+t.TempDir())
	cmd.SysProcAttr = &syscall.SysProcAttr{
		Cloneflags: syscall.CLONE_NEWUSER | syscall.CLONE_NEWNS, AmbientCaps: []uintptr{unix.CAP_SYS_ADMIN},
		UidMappings: []syscall.SysProcIDMap{{ContainerID: os.Getuid(), HostID: os.Getuid(), Size: 1}},
		GidMappings: []syscall.SysProcIDMap{{ContainerID: os.Getgid(), HostID: os.Getgid(), Size: 1}},
	}
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("mountns bind-mount test failed: %v\n%s", err, out)
	}
}

func setupSameMountSubvolumeFixture(t *testing.T) (srcRoot, dstRoot, treeDir string, from, to fseffect.Location, identity string) {
	t.Helper()
	base := t.TempDir()
	srcRoot = filepath.Join(base, "src")
	dstRoot = filepath.Join(base, "dst")
	treeDir = filepath.Join(srcRoot, "tree")
	testutil.FailErr(t, "create dirs", errors.Join(
		os.MkdirAll(filepath.Join(treeDir, "nested"), 0o700),
		os.MkdirAll(dstRoot, 0o700),
	))
	testutil.FailErr(t, "seed original file", os.WriteFile(filepath.Join(treeDir, "nested", "item.txt"), []byte("original"), 0o600))
	testutil.FailErr(t, "seed symlink", os.Symlink("nested/item.txt", filepath.Join(treeDir, "link")))
	id, err := fspath.EntryIdentity(treeDir)
	testutil.FailErr(t, "read tree identity", err)
	return srcRoot, dstRoot, treeDir, fseffect.Location{Root: srcRoot, Rel: "tree"}, fseffect.Location{Root: dstRoot, Rel: "tree"}, id
}

func TestRelocateSameMountSubvolumeGuardsConcurrentMutations(t *testing.T) {
	t.Run("new file added after copy keeps original and reports error", testSubvolumeRelocateNewFileAddedAfterCopy)
	t.Run("existing file changed after copy keeps original and reports error", testSubvolumeRelocateExistingFileChangedAfterCopy)
	t.Run("unchanged tree relocates and removes original", testSubvolumeRelocateUnchangedTree)
	t.Run("read-only folder in tree relocates and removes original", testSubvolumeRelocateReadOnlyFolder)
	t.Run("hard links in tree relocate and remove original", testSubvolumeRelocateHardLinks)
	t.Run("mid-removal failure through platformMove keeps trashinfo and complete trash copy", testSubvolumePlatformMoveMidRemovalFailure)
	t.Run("tree change with old path recreated before rename back keeps copy, trashinfo, and original", testSubvolumePlatformMoveOldPathRecreated)
	t.Run("error after stage rename restores original when free and keeps copy when occupied", testSubvolumePlatformMoveErrorAfterStageRename)
	t.Run("rollback does not delete third-party file placed at destination", testSubvolumeRelocateRollbackPreservesThirdPartyDest)
	t.Run("late write through open handle before removal preserves both copies", testSubvolumeRelocateLateWritePreservesBothCopies)
	t.Run("rollback preserves unknown entry added inside published destination", testSubvolumeRollbackUnknownFile)
	t.Run("missing destination entry stops before first unlink and keeps trash record on restore", testSubvolumeRestoreMissingDestinationEntry)
	t.Run("source removal refuses to delete symlink or empty folder when destination copy is missing", testSubvolumeMissingDestinationLinks)
	t.Run("failure before first unlink rolls back and keeps trash record when destination unverified", testSubvolumeFailureBeforeFirstUnlink)
	t.Run("destination damaged after first file unlinked keeps trash record and remaining staged file", testSubvolumeDestinationDamagedMidRemoval)
}

func testSubvolumeRelocateNewFileAddedAfterCopy(t *testing.T) {
	_, dstRoot, treeDir, from, to, identity := setupSameMountSubvolumeFixture(t)
	ops := subvolumeRelocateOps{
		afterClone: func() {
			testutil.FailErr(t, "add new file after copy", os.WriteFile(filepath.Join(treeDir, "nested", "added.txt"), []byte("new-work"), 0o600))
		},
	}

	err := relocateSameMountSubvolumeWithOps(from, to, identity, ops)
	if !errors.Is(err, fseffect.ErrPostcondition) {
		t.Fatalf("relocateSameMountSubvolume with added file = %v, want ErrPostcondition", err)
	}
	if body, readErr := os.ReadFile(filepath.Join(treeDir, "nested", "added.txt")); readErr != nil || string(body) != "new-work" {
		t.Fatalf("added file lost or changed: %q, %v", body, readErr)
	}
	if body, readErr := os.ReadFile(filepath.Join(treeDir, "nested", "item.txt")); readErr != nil || string(body) != "original" {
		t.Fatalf("original file lost or changed: %q, %v", body, readErr)
	}
	if _, statErr := os.Lstat(filepath.Join(dstRoot, "tree")); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("destination copy was not cleaned up: %v", statErr)
	}
}

func testSubvolumeRelocateExistingFileChangedAfterCopy(t *testing.T) {
	_, dstRoot, treeDir, from, to, identity := setupSameMountSubvolumeFixture(t)
	ops := subvolumeRelocateOps{
		afterClone: func() {
			testutil.FailErr(t, "modify file after copy", os.WriteFile(filepath.Join(treeDir, "nested", "item.txt"), []byte("modified-after-copy"), 0o600))
		},
	}

	err := relocateSameMountSubvolumeWithOps(from, to, identity, ops)
	if !errors.Is(err, fseffect.ErrPostcondition) {
		t.Fatalf("relocateSameMountSubvolume with modified file = %v, want ErrPostcondition", err)
	}
	if body, readErr := os.ReadFile(filepath.Join(treeDir, "nested", "item.txt")); readErr != nil || string(body) != "modified-after-copy" {
		t.Fatalf("modified file lost or changed: %q, %v", body, readErr)
	}
	if _, statErr := os.Lstat(filepath.Join(dstRoot, "tree")); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("destination copy was not cleaned up: %v", statErr)
	}
}

func testSubvolumeRelocateUnchangedTree(t *testing.T) {
	_, dstRoot, treeDir, from, to, identity := setupSameMountSubvolumeFixture(t)

	if err := relocateSameMountSubvolumeWithOps(from, to, identity, subvolumeRelocateOps{}); err != nil {
		t.Fatalf("relocateSameMountSubvolume on unchanged tree = %v, want nil", err)
	}
	if _, statErr := os.Lstat(treeDir); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("original tree still exists after unchanged relocation: %v", statErr)
	}
	if body, readErr := os.ReadFile(filepath.Join(dstRoot, "tree", "nested", "item.txt")); readErr != nil || string(body) != "original" {
		t.Fatalf("relocated file = %q, %v", body, readErr)
	}
	if link, readErr := os.Readlink(filepath.Join(dstRoot, "tree", "link")); readErr != nil || link != "nested/item.txt" {
		t.Fatalf("relocated symlink = %q, %v", link, readErr)
	}
}

func testSubvolumeRelocateReadOnlyFolder(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("must run as non-root to enforce 0555 directory permissions")
	}
	_, dstRoot, treeDir, from, to, identity := setupSameMountSubvolumeFixture(t)
	roDir := filepath.Join(treeDir, "readonly")
	testutil.FailErr(t, "create readonly dir", os.MkdirAll(roDir, 0o700))
	testutil.FailErr(t, "seed readonly file", os.WriteFile(filepath.Join(roDir, "locked.txt"), []byte("locked"), 0o400))
	testutil.FailErr(t, "chmod readonly dir", os.Chmod(roDir, 0o555))
	t.Cleanup(func() {
		_ = os.Chmod(roDir, 0o700)
		_ = os.Chmod(filepath.Join(dstRoot, "tree", "readonly"), 0o700)
	})

	if err := relocateSameMountSubvolumeWithOps(from, to, identity, subvolumeRelocateOps{}); err != nil {
		t.Fatalf("relocateSameMountSubvolume with 0555 folder = %v, want nil", err)
	}
	if _, statErr := os.Lstat(treeDir); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("original tree still exists after 0555 relocation: %v", statErr)
	}
	if body, readErr := os.ReadFile(filepath.Join(dstRoot, "tree", "readonly", "locked.txt")); readErr != nil || string(body) != "locked" {
		t.Fatalf("relocated readonly file = %q, %v", body, readErr)
	}
}

func testSubvolumeRelocateHardLinks(t *testing.T) {
	_, dstRoot, treeDir, from, to, identity := setupSameMountSubvolumeFixture(t)
	first := filepath.Join(treeDir, "nested", "hard-a.txt")
	second := filepath.Join(treeDir, "nested", "hard-b.txt")
	testutil.FailErr(t, "write first hard link", os.WriteFile(first, []byte("shared-inode"), 0o600))
	testutil.FailErr(t, "create second hard link", os.Link(first, second))

	if err := relocateSameMountSubvolumeWithOps(from, to, identity, subvolumeRelocateOps{}); err != nil {
		t.Fatalf("relocateSameMountSubvolume with hard links = %v, want nil", err)
	}
	if _, statErr := os.Lstat(treeDir); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("original tree still exists after hard-link relocation: %v", statErr)
	}
	for _, name := range []string{"hard-a.txt", "hard-b.txt"} {
		if body, readErr := os.ReadFile(filepath.Join(dstRoot, "tree", "nested", name)); readErr != nil || string(body) != "shared-inode" {
			t.Fatalf("relocated %s = %q, %v", name, body, readErr)
		}
	}
}

func testSubvolumePlatformMoveMidRemovalFailure(t *testing.T) {
	base := t.TempDir()
	t.Setenv("XDG_DATA_HOME", filepath.Join(base, "xdg"))
	srcParent := filepath.Join(base, "src")
	treeDir := filepath.Join(srcParent, "tree")
	testutil.FailErr(t, "create dirs", os.MkdirAll(treeDir, 0o700))
	testutil.FailErr(t, "write a.txt", os.WriteFile(filepath.Join(treeDir, "a.txt"), []byte("alpha"), 0o600))
	testutil.FailErr(t, "write b.txt", os.WriteFile(filepath.Join(treeDir, "b.txt"), []byte("beta"), 0o600))
	openB, err := os.OpenFile(filepath.Join(treeDir, "b.txt"), os.O_WRONLY|os.O_APPEND, 0o600)
	testutil.FailErr(t, "open b.txt handle", err)
	t.Cleanup(func() { _ = openB.Close() })

	ops := subvolumeRelocateOps{
		relocate: func(fseffect.Location, fseffect.Location, string) error { return unix.EXDEV },
		beforeEntryUnlink: func(rel string) {
			if rel == "b.txt" {
				_, werr := openB.WriteString("-mutated")
				testutil.FailErr(t, "mutate b.txt mid-removal", werr)
			}
		},
	}

	receipt, err := platformMoveWithOps(treeDir, ops)
	if !errors.Is(err, ErrSubvolumeSourceCleanupIncomplete) {
		t.Fatalf("platformMove = %v, want ErrSubvolumeSourceCleanupIncomplete", err)
	}
	staged, globErr := filepath.Glob(filepath.Join(srcParent, ".pw-trash-remove-*"))
	testutil.FailErr(t, "find staged source", globErr)
	if len(staged) != 1 || !strings.Contains(err.Error(), staged[0]) {
		t.Fatalf("cleanup error %v, staged paths %v", err, staged)
	}
	if body, readErr := os.ReadFile(filepath.Join(staged[0], "b.txt")); readErr != nil || string(body) != "beta-mutated" {
		t.Fatalf("staged b.txt = %q, %v", body, readErr)
	}
	if _, statErr := os.Lstat(receipt.Metadata); statErr != nil {
		t.Fatalf(".trashinfo was deleted after removal began: %v", statErr)
	}
	if body, readErr := os.ReadFile(filepath.Join(receipt.Path, "a.txt")); readErr != nil || string(body) != "alpha" {
		t.Fatalf("trash copy missing a.txt: %q, %v", body, readErr)
	}
	if body, readErr := os.ReadFile(filepath.Join(receipt.Path, "b.txt")); readErr != nil || string(body) != "beta" {
		t.Fatalf("trash copy missing b.txt: %q, %v", body, readErr)
	}
}

func testSubvolumePlatformMoveOldPathRecreated(t *testing.T) {
	base := t.TempDir()
	t.Setenv("XDG_DATA_HOME", filepath.Join(base, "xdg"))
	srcParent := filepath.Join(base, "src")
	treeDir := filepath.Join(srcParent, "tree")
	testutil.FailErr(t, "create dirs", os.MkdirAll(treeDir, 0o700))
	testutil.FailErr(t, "write a.txt", os.WriteFile(filepath.Join(treeDir, "a.txt"), []byte("alpha"), 0o600))

	ops := subvolumeRelocateOps{
		relocate: func(fseffect.Location, fseffect.Location, string) error { return unix.EXDEV },
		afterClone: func() {
			testutil.FailErr(t, "mutate tree after clone", os.WriteFile(filepath.Join(treeDir, "a.txt"), []byte("alpha-mutated"), 0o600))
		},
		afterStage: func() {
			testutil.FailErr(t, "recreate old path", os.WriteFile(treeDir, []byte("replacement"), 0o600))
		},
	}

	receipt, err := platformMoveWithOps(treeDir, ops)
	if !errors.Is(err, ErrSubvolumeSourceLeftover) {
		t.Fatalf("platformMove = %v, want ErrSubvolumeSourceLeftover", err)
	}
	if !strings.Contains(err.Error(), ".pw-trash-remove-") {
		t.Fatalf("leftover error must name private staged path, got: %v", err)
	}
	if _, statErr := os.Lstat(receipt.Metadata); statErr != nil {
		t.Fatalf(".trashinfo was deleted when rename back failed: %v", statErr)
	}
	if body, readErr := os.ReadFile(filepath.Join(receipt.Path, "a.txt")); readErr != nil || string(body) != "alpha" {
		t.Fatalf("trash copy was deleted or corrupted: %q, %v", body, readErr)
	}
	if body, readErr := os.ReadFile(treeDir); readErr != nil || string(body) != "replacement" {
		t.Fatalf("recreated old path was overwritten: %q, %v", body, readErr)
	}
	matches, globErr := filepath.Glob(filepath.Join(srcParent, ".pw-trash-remove-*"))
	testutil.FailErr(t, "glob staged path", globErr)
	if len(matches) != 1 {
		t.Fatalf("staged original entries = %v, want 1", matches)
	}
	if body, readErr := os.ReadFile(filepath.Join(matches[0], "a.txt")); readErr != nil || string(body) != "alpha-mutated" {
		t.Fatalf("staged original content = %q, %v", body, readErr)
	}
}

func testSubvolumePlatformMoveErrorAfterStageRename(t *testing.T) {
	for _, occupyOldPath := range []bool{false, true} {
		name := "free_old_path"
		if occupyOldPath {
			name = "occupied_old_path"
		}
		t.Run(name, func(t *testing.T) {
			base := t.TempDir()
			t.Setenv("XDG_DATA_HOME", filepath.Join(base, "xdg"))
			srcParent := filepath.Join(base, "src")
			treeDir := filepath.Join(srcParent, "tree")
			testutil.FailErr(t, "create dirs", os.MkdirAll(treeDir, 0o700))
			testutil.FailErr(t, "write a.txt", os.WriteFile(filepath.Join(treeDir, "a.txt"), []byte("alpha"), 0o600))

			syncErr := errors.New("simulated directory sync failure after rename")
			ops := subvolumeRelocateOps{
				relocate: func(fseffect.Location, fseffect.Location, string) error { return unix.EXDEV },
				stageSource: func(from, to fseffect.Location, id string) error {
					if err := fseffect.RelocateGuarded(from, to, id); err != nil {
						return err
					}
					if occupyOldPath {
						if err := os.WriteFile(filepath.Join(from.Root, from.Rel), []byte("replacement"), 0o600); err != nil {
							return err
						}
					}
					return syncErr
				},
			}

			receipt, err := platformMoveWithOps(treeDir, ops)
			if !errors.Is(err, syncErr) {
				t.Fatalf("platformMove = %v, want wrapped sync error", err)
			}
			if !occupyOldPath {
				if HasSourceLeftover(err) {
					t.Fatalf("unexpected leftover error after clean restore: %v", err)
				}
				if body, readErr := os.ReadFile(filepath.Join(treeDir, "a.txt")); readErr != nil || string(body) != "alpha" {
					t.Fatalf("original was not restored to old path: %q, %v", body, readErr)
				}
				if _, statErr := os.Lstat(receipt.Path); !errors.Is(statErr, os.ErrNotExist) {
					t.Fatalf("trash copy was not cleaned up after restore: %v", statErr)
				}
				if _, statErr := os.Lstat(receipt.Metadata); !errors.Is(statErr, os.ErrNotExist) {
					t.Fatalf(".trashinfo was not cleaned up after restore: %v", statErr)
				}
				return
			}
			if !errors.Is(err, ErrSubvolumeSourceLeftover) {
				t.Fatalf("platformMove = %v, want ErrSubvolumeSourceLeftover", err)
			}
			if !strings.Contains(err.Error(), ".pw-trash-remove-") {
				t.Fatalf("leftover error must name private staged path, got: %v", err)
			}
			if body, readErr := os.ReadFile(filepath.Join(receipt.Path, "a.txt")); readErr != nil || string(body) != "alpha" {
				t.Fatalf("trash copy was deleted when old path was occupied: %q, %v", body, readErr)
			}
			if _, statErr := os.Lstat(receipt.Metadata); statErr != nil {
				t.Fatalf(".trashinfo was deleted when old path was occupied: %v", statErr)
			}
			if body, readErr := os.ReadFile(treeDir); readErr != nil || string(body) != "replacement" {
				t.Fatalf("recreated old path was overwritten: %q, %v", body, readErr)
			}
		})
	}
}

func testSubvolumeRelocateRollbackPreservesThirdPartyDest(t *testing.T) {
	_, dstRoot, treeDir, from, to, identity := setupSameMountSubvolumeFixture(t)
	dstPath := filepath.Join(dstRoot, "tree")

	ops := subvolumeRelocateOps{
		afterClone: func() {
			// Simulate a third party replacing the destination and mutating the source
			// so relocation must roll back without touching the third-party file.
			testutil.FailErr(t, "remove cloned dest to simulate third-party takeover", os.RemoveAll(dstPath))
			testutil.FailErr(t, "write third-party file at dest", os.WriteFile(dstPath, []byte("third-party-data"), 0o600))
			testutil.FailErr(t, "mutate source to force rollback", os.WriteFile(filepath.Join(treeDir, "nested", "item.txt"), []byte("mutated-src"), 0o600))
		},
	}

	if err := relocateSameMountSubvolumeWithOps(from, to, identity, ops); err == nil {
		t.Fatal("relocateSameMountSubvolume succeeded despite mutated source")
	}
	body, readErr := os.ReadFile(dstPath)
	if readErr != nil || string(body) != "third-party-data" {
		t.Fatalf("rollback deleted or corrupted third-party file at destination: %q, %v", body, readErr)
	}
}

func testSubvolumeRelocateLateWritePreservesBothCopies(t *testing.T) {
	srcParent, dstRoot, treeDir, from, to, identity := setupSameMountSubvolumeFixture(t)
	itemPath := filepath.Join(treeDir, "nested", "item.txt")
	openWriter, err := os.OpenFile(itemPath, os.O_WRONLY|os.O_APPEND, 0o600)
	testutil.FailErr(t, "open file handle before relocation", err)
	t.Cleanup(func() { _ = openWriter.Close() })

	ops := subvolumeRelocateOps{
		beforeEntryUnlink: func(rel string) {
			if strings.HasSuffix(rel, "item.txt") {
				_, werr := openWriter.WriteString("-late-write")
				testutil.FailErr(t, "write through open handle before removal", werr)
			}
		},
	}

	err = relocateSameMountSubvolumeWithOps(from, to, identity, ops)
	if !errors.Is(err, ErrSubvolumeSourceCleanupIncomplete) {
		t.Fatalf("relocateSameMountSubvolume = %v, want ErrSubvolumeSourceCleanupIncomplete when open file changed", err)
	}
	if body, readErr := os.ReadFile(filepath.Join(dstRoot, "tree", "nested", "item.txt")); readErr != nil || string(body) != "original" {
		t.Fatalf("destination copy = %q, %v, want original", body, readErr)
	}
	matches, globErr := filepath.Glob(filepath.Join(srcParent, ".pw-trash-remove-*"))
	testutil.FailErr(t, "glob staged source", globErr)
	if len(matches) != 1 {
		t.Fatalf("staged source entries = %v, want 1 preserved copy", matches)
	}
	if body, readErr := os.ReadFile(filepath.Join(matches[0], "nested", "item.txt")); readErr != nil || string(body) != "original-late-write" {
		t.Fatalf("staged source content = %q, %v, want original-late-write", body, readErr)
	}
}

func testSubvolumeRollbackUnknownFile(t *testing.T) {
	_, dstRoot, treeDir, from, to, identity := setupSameMountSubvolumeFixture(t)
	dstExtra := filepath.Join(dstRoot, "tree", "added-by-other.txt")

	ops := subvolumeRelocateOps{
		afterClone: func() {
			testutil.FailErr(t, "add unknown file in published destination", os.WriteFile(dstExtra, []byte("keep-me"), 0o600))
			testutil.FailErr(t, "mutate source to force rollback", os.WriteFile(filepath.Join(treeDir, "nested", "item.txt"), []byte("mutated-src"), 0o600))
		},
	}

	if err := relocateSameMountSubvolumeWithOps(from, to, identity, ops); err == nil {
		t.Fatal("relocateSameMountSubvolume succeeded despite mutated source")
	}
	if body, readErr := os.ReadFile(dstExtra); readErr != nil || string(body) != "keep-me" {
		t.Fatalf("rollback deleted unknown file in destination: %q, %v", body, readErr)
	}
}

func testSubvolumeMissingDestinationLinks(t *testing.T) {
	base := t.TempDir()
	srcParent := filepath.Join(base, "src")
	dstRoot := filepath.Join(base, "dst")
	treeDir := filepath.Join(srcParent, "tree")
	emptyDir := filepath.Join(treeDir, "empty")
	testutil.FailErr(t, "create dirs", os.MkdirAll(emptyDir, 0o700))
	testutil.FailErr(t, "create dst", os.MkdirAll(dstRoot, 0o700))
	testutil.FailErr(t, "create symlink", os.Symlink("target-name", filepath.Join(treeDir, "link")))
	identity, err := fspath.EntryIdentity(treeDir)
	testutil.FailErr(t, "identify tree", err)
	from := fseffect.Location{Root: srcParent, Rel: "tree"}
	to := fseffect.Location{Root: dstRoot, Rel: "tree"}

	ops := subvolumeRelocateOps{
		afterStage: func() {
			testutil.FailErr(t, "remove destination symlink copy", os.Remove(filepath.Join(dstRoot, "tree", "link")))
			testutil.FailErr(t, "remove destination empty dir copy", os.Remove(filepath.Join(dstRoot, "tree", "empty")))
		},
	}

	err = relocateSameMountSubvolumeWithOps(from, to, identity, ops)
	if err == nil || HasSourceLeftover(err) {
		t.Fatalf("missing destination entries should prevent removal: %v", err)
	}
	if target, linkErr := os.Readlink(filepath.Join(treeDir, "link")); linkErr != nil || target != "target-name" {
		t.Fatalf("original symlink target = %q, %v", target, linkErr)
	}
	if entries, dirErr := os.ReadDir(emptyDir); dirErr != nil || len(entries) != 0 {
		t.Fatalf("original empty directory = %v, %v", entries, dirErr)
	}
}

func testSubvolumeRestoreMissingDestinationEntry(t *testing.T) {
	base := t.TempDir()
	t.Setenv("XDG_DATA_HOME", filepath.Join(base, "xdg"))
	dst := fseffect.Location{Root: filepath.Join(base, "src"), Rel: "tree"}
	tree := filepath.Join(dst.Root, dst.Rel)
	testutil.FailErr(t, "create tree", os.MkdirAll(tree, 0o700))
	files := map[string]string{"a.txt": "alpha", "b.txt": "beta"}
	for name, body := range files {
		testutil.FailErr(t, "write "+name, os.WriteFile(filepath.Join(tree, name), []byte(body), 0o600))
	}
	receipt, err := Move(t.Context(), tree)
	testutil.FailErr(t, "trash tree", err)
	metadata, err := os.ReadFile(receipt.Metadata)
	testutil.FailErr(t, "read trash record", err)

	var missing string
	ops := subvolumeRelocateOps{
		relocate: func(fseffect.Location, fseffect.Location, string) error { return unix.EXDEV },
		beforeEntryUnlink: func(rel string) {
			if missing != "" {
				return
			}
			// Whichever file is visited first still has a valid copy. Only
			// checking the whole tree can save it before the first unlink.
			for name := range files {
				if name != rel {
					missing = name
					testutil.FailErr(t, "remove destination "+name, os.Remove(filepath.Join(tree, name)))
					return
				}
			}
		},
	}
	err = RestoreWith(t.Context(), receipt, dst, func(from, to fseffect.Location, id string) error {
		return relocateLinuxEntryWithOps(from, to, id, ops)
	})
	if missing == "" || err == nil || HasSourceLeftover(err) {
		t.Errorf("restore with missing destination %q returned %v", missing, err)
	}
	if got, readErr := os.ReadFile(receipt.Metadata); readErr != nil || string(got) != string(metadata) {
		t.Errorf("trash record changed: %q, %v", got, readErr)
	}
	for name, want := range files {
		if got, readErr := os.ReadFile(filepath.Join(receipt.Path, name)); readErr != nil || string(got) != want {
			t.Errorf("original %s = %q, %v, want %q", name, got, readErr, want)
		}
	}
}

func testSubvolumeFailureBeforeFirstUnlink(t *testing.T) {
	t.Run("restores staged source and keeps trash record", func(t *testing.T) {
		base := t.TempDir()
		t.Setenv("XDG_DATA_HOME", filepath.Join(base, "xdg"))
		dst := fseffect.Location{Root: filepath.Join(base, "src"), Rel: "tree"}
		tree := filepath.Join(dst.Root, dst.Rel)
		testutil.FailErr(t, "create tree", os.MkdirAll(tree, 0o700))
		testutil.FailErr(t, "write a.txt", os.WriteFile(filepath.Join(tree, "a.txt"), []byte("alpha"), 0o600))
		receipt, err := Move(t.Context(), tree)
		testutil.FailErr(t, "trash tree", err)
		metadata, err := os.ReadFile(receipt.Metadata)
		testutil.FailErr(t, "read trash record", err)

		ops := subvolumeRelocateOps{
			relocate: func(fseffect.Location, fseffect.Location, string) error { return unix.EXDEV },
			afterStage: func() {
				// Change the staged directory's permissions so TreeRemoval fails
				// before BeforeFirstUnlink runs while verifyCopiedEntry still passes.
				staged, globErr := filepath.Glob(filepath.Join(filepath.Dir(receipt.Path), ".pw-trash-remove-*"))
				testutil.FailErr(t, "glob staged source", globErr)
				if len(staged) != 1 {
					t.Fatalf("staged entries = %v, want 1", staged)
				}
				testutil.FailErr(t, "chmod staged dir", os.Chmod(staged[0], 0o755))
			},
		}
		err = RestoreWith(t.Context(), receipt, dst, func(from, to fseffect.Location, id string) error {
			return relocateLinuxEntryWithOps(from, to, id, ops)
		})
		if err == nil || HasSourceLeftover(err) {
			t.Fatalf("restore with failure before first unlink = %v, want error without HasSourceLeftover", err)
		}
		if got, readErr := os.ReadFile(receipt.Metadata); readErr != nil || string(got) != string(metadata) {
			t.Errorf("trash record changed or deleted: %q, %v", got, readErr)
		}
		if got, readErr := os.ReadFile(filepath.Join(receipt.Path, "a.txt")); readErr != nil || string(got) != "alpha" {
			t.Errorf("staged source was not restored to trash path: %q, %v", got, readErr)
		}
		if _, statErr := os.Lstat(tree); !errors.Is(statErr, os.ErrNotExist) {
			t.Errorf("destination copy was not cleaned up on rollback: %v", statErr)
		}
	})

	t.Run("occupied source path with damaged destination does not report ErrSubvolumeSourceLeftover", func(t *testing.T) {
		base := t.TempDir()
		t.Setenv("XDG_DATA_HOME", filepath.Join(base, "xdg"))
		dst := fseffect.Location{Root: filepath.Join(base, "src"), Rel: "tree"}
		tree := filepath.Join(dst.Root, dst.Rel)
		testutil.FailErr(t, "create tree", os.MkdirAll(tree, 0o700))
		testutil.FailErr(t, "write a.txt", os.WriteFile(filepath.Join(tree, "a.txt"), []byte("alpha"), 0o600))
		receipt, err := Move(t.Context(), tree)
		testutil.FailErr(t, "trash tree", err)
		metadata, err := os.ReadFile(receipt.Metadata)
		testutil.FailErr(t, "read trash record", err)

		ops := subvolumeRelocateOps{
			relocate: func(fseffect.Location, fseffect.Location, string) error { return unix.EXDEV },
			afterStage: func() {
				staged, globErr := filepath.Glob(filepath.Join(filepath.Dir(receipt.Path), ".pw-trash-remove-*"))
				testutil.FailErr(t, "glob staged source", globErr)
				if len(staged) != 1 {
					t.Fatalf("staged entries = %v, want 1", staged)
				}
				testutil.FailErr(t, "chmod staged dir", os.Chmod(staged[0], 0o755))
				// Occupy the original trash path so rollback cannot restore it,
				// and damage the destination copy so rollback must not claim it is intact.
				testutil.FailErr(t, "occupy trash path", os.WriteFile(receipt.Path, []byte("occupant"), 0o600))
				testutil.FailErr(t, "damage destination copy", os.WriteFile(filepath.Join(tree, "a.txt"), []byte("corrupt"), 0o600))
			},
		}
		err = RestoreWith(t.Context(), receipt, dst, func(from, to fseffect.Location, id string) error {
			return relocateLinuxEntryWithOps(from, to, id, ops)
		})
		if err == nil || HasSourceLeftover(err) {
			t.Fatalf("restore with unverified destination = %v, want error without HasSourceLeftover", err)
		}
		if got, readErr := os.ReadFile(receipt.Metadata); readErr != nil || string(got) != string(metadata) {
			t.Errorf("trash record changed or deleted: %q, %v", got, readErr)
		}
		staged, globErr := filepath.Glob(filepath.Join(filepath.Dir(receipt.Path), ".pw-trash-remove-*"))
		testutil.FailErr(t, "glob staged source", globErr)
		if len(staged) != 1 || !strings.Contains(err.Error(), staged[0]) {
			t.Fatalf("error %v must name staged source %v", err, staged)
		}
		if got, readErr := os.ReadFile(filepath.Join(staged[0], "a.txt")); readErr != nil || string(got) != "alpha" {
			t.Errorf("staged source content = %q, %v, want alpha", got, readErr)
		}
	})
}

func testSubvolumeDestinationDamagedMidRemoval(t *testing.T) {
	base := t.TempDir()
	t.Setenv("XDG_DATA_HOME", filepath.Join(base, "xdg"))
	dst := fseffect.Location{Root: filepath.Join(base, "src"), Rel: "tree"}
	tree := filepath.Join(dst.Root, dst.Rel)
	testutil.FailErr(t, "create tree", os.MkdirAll(tree, 0o700))
	files := map[string]string{"a.txt": "alpha", "b.txt": "beta"}
	for name, body := range files {
		testutil.FailErr(t, "write "+name, os.WriteFile(filepath.Join(tree, name), []byte(body), 0o600))
	}
	receipt, err := Move(t.Context(), tree)
	testutil.FailErr(t, "trash tree", err)
	metadata, err := os.ReadFile(receipt.Metadata)
	testutil.FailErr(t, "read trash record", err)

	var seenFiles int
	var damaged string
	ops := subvolumeRelocateOps{
		relocate: func(fseffect.Location, fseffect.Location, string) error { return unix.EXDEV },
		beforeEntryUnlink: func(rel string) {
			if _, ok := files[rel]; !ok {
				return
			}
			seenFiles++
			if seenFiles == 2 {
				damaged = rel
				testutil.FailErr(t, "damage second file in destination", os.WriteFile(filepath.Join(tree, rel), []byte("corrupt"), 0o600))
			}
		},
	}
	err = RestoreWith(t.Context(), receipt, dst, func(from, to fseffect.Location, id string) error {
		return relocateLinuxEntryWithOps(from, to, id, ops)
	})
	if damaged == "" || err == nil || HasSourceLeftover(err) {
		t.Fatalf("restore with mid-removal destination damage (%q) = %v, want error without HasSourceLeftover", damaged, err)
	}
	if got, readErr := os.ReadFile(receipt.Metadata); readErr != nil || string(got) != string(metadata) {
		t.Errorf("trash record changed or deleted: %q, %v", got, readErr)
	}
	staged, globErr := filepath.Glob(filepath.Join(filepath.Dir(receipt.Path), ".pw-trash-remove-*"))
	testutil.FailErr(t, "glob staged source", globErr)
	if len(staged) != 1 || !strings.Contains(err.Error(), staged[0]) {
		t.Fatalf("error %v must name staged source %v", err, staged)
	}
	if got, readErr := os.ReadFile(filepath.Join(staged[0], damaged)); readErr != nil || string(got) != files[damaged] {
		t.Errorf("staged surviving file %s = %q, %v, want %q", damaged, got, readErr, files[damaged])
	}
}
