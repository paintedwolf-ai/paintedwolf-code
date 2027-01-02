package pythonruntime

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/policycode"
	experimentalsys "github.com/tetratelabs/wazero/experimental/sys"
)

func assertFileUnchanged(t *testing.T, path string, wantBytes []byte, wantModTime time.Time, label string) {
	t.Helper()
	gotBytes, rerr := os.ReadFile(path)
	if rerr != nil {
		t.Fatalf("%s: read file failed: %v", label, rerr)
	}
	if string(gotBytes) != string(wantBytes) {
		t.Fatalf("%s mutated bytes: got %q, want %q", label, string(gotBytes), string(wantBytes))
	}
	gotInfo, serr := os.Stat(path)
	if serr != nil {
		t.Fatalf("%s: stat file failed: %v", label, serr)
	}
	if !gotInfo.ModTime().Equal(wantModTime) {
		t.Fatalf("%s mutated mtime: got %v, want %v", label, gotInfo.ModTime(), wantModTime)
	}
}

func TestConfinedTempFSInvalidPathsAndNilGuards(t *testing.T) {
	t.Parallel()

	if _, err := NewConfinedTempFS(filepath.Join(t.TempDir(), "missing"), false, nil); err == nil {
		t.Fatal("NewConfinedTempFS on missing directory must fail")
	}
	var nilFS *ConfinedTempFS
	if err := nilFS.Close(); err != nil {
		t.Fatalf("nil ConfinedTempFS.Close: %v", err)
	}
	if _, errno := nilFS.Stat("."); errno != experimentalsys.EIO {
		t.Fatalf("nil ConfinedTempFS.Stat: got %v, want EIO", errno)
	}

	tfs, err := NewConfinedTempFS(t.TempDir(), false, nil)
	if err != nil {
		t.Fatalf("NewConfinedTempFS: %v", err)
	}
	defer func() { _ = tfs.Close() }()

	for _, bad := range []struct {
		p    string
		want experimentalsys.Errno
	}{
		{"bad\x00name", experimentalsys.EINVAL},
		{"/abs", experimentalsys.EPERM},
		{"../escape", experimentalsys.EPERM},
	} {
		if _, errno := tfs.OpenFile(bad.p, experimentalsys.O_RDONLY, 0); errno != bad.want {
			t.Fatalf("OpenFile(%q): got %v, want %v", bad.p, errno, bad.want)
		}
		if _, errno := tfs.Stat(bad.p); errno != bad.want {
			t.Fatalf("Stat(%q): got %v, want %v", bad.p, errno, bad.want)
		}
		if _, errno := tfs.Lstat(bad.p); errno != bad.want {
			t.Fatalf("Lstat(%q): got %v, want %v", bad.p, errno, bad.want)
		}
		if errno := tfs.Mkdir(bad.p, 0); errno != bad.want {
			t.Fatalf("Mkdir(%q): got %v, want %v", bad.p, errno, bad.want)
		}
		if errno := tfs.Rmdir(bad.p); errno != bad.want {
			t.Fatalf("Rmdir(%q): got %v, want %v", bad.p, errno, bad.want)
		}
		if errno := tfs.Rename(bad.p, "ok"); errno != bad.want {
			t.Fatalf("Rename(%q, ok): got %v, want %v", bad.p, errno, bad.want)
		}
		if errno := tfs.Rename("ok", bad.p); errno != bad.want {
			t.Fatalf("Rename(ok, %q): got %v, want %v", bad.p, errno, bad.want)
		}
		if _, errno := tfs.Readlink(bad.p); errno != bad.want {
			t.Fatalf("Readlink(%q): got %v, want %v", bad.p, errno, bad.want)
		}
		if errno := tfs.Symlink("target", bad.p); errno != bad.want {
			t.Fatalf("Symlink(target, %q): got %v, want %v", bad.p, errno, bad.want)
		}
		if errno := tfs.UtimensWithFollow(bad.p, experimentalsys.UTIME_OMIT, experimentalsys.UTIME_OMIT, true); errno != bad.want {
			t.Fatalf("UtimensWithFollow(%q): got %v, want %v", bad.p, errno, bad.want)
		}
	}
}

func TestConfinedTempFSFileOpsSymlinksAndReplacement(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	tfs, err := NewConfinedTempFS(dir, false, nil)
	if err != nil {
		t.Fatalf("NewConfinedTempFS: %v", err)
	}
	defer func() { _ = tfs.Close() }()

	if errno := tfs.Mkdir("sub", 0); errno != 0 {
		t.Fatalf("Mkdir(sub): %v", errno)
	}
	f, errno := tfs.OpenFile("sub/data.txt", experimentalsys.O_RDWR|experimentalsys.O_CREAT|experimentalsys.O_TRUNC, 0)
	if errno != 0 {
		t.Fatalf("OpenFile create: %v", errno)
	}
	if _, errno := f.Write([]byte("hello")); errno != 0 {
		t.Fatalf("Write: %v", errno)
	}
	if _, errno := f.Pwrite([]byte("world"), 5); errno != 0 {
		t.Fatalf("Pwrite: %v", errno)
	}
	if pos, errno := f.Seek(0, io.SeekStart); errno != 0 || pos != 0 {
		t.Fatalf("Seek: pos=%d errno=%v", pos, errno)
	}
	buf := make([]byte, 16)
	if n, errno := f.Read(buf); errno != 0 || string(buf[:n]) != "helloworld" {
		t.Fatalf("Read: n=%d data=%q errno=%v", n, string(buf[:n]), errno)
	}
	pbuf := make([]byte, 5)
	if n, errno := f.Pread(pbuf, 5); errno != 0 || string(pbuf[:n]) != "world" {
		t.Fatalf("Pread: n=%d data=%q errno=%v", n, string(pbuf[:n]), errno)
	}
	if errno := f.Truncate(5); errno != 0 {
		t.Fatalf("Truncate: %v", errno)
	}
	if errno := f.Sync(); errno != 0 {
		t.Fatalf("Sync: %v", errno)
	}
	if errno := f.Datasync(); errno != 0 {
		t.Fatalf("Datasync: %v", errno)
	}
	if _, errno := f.Dev(); errno != 0 {
		t.Fatalf("Dev: %v", errno)
	}
	if _, errno := f.Ino(); errno != 0 {
		t.Fatalf("Ino: %v", errno)
	}
	if isDir, errno := f.IsDir(); errno != 0 || isDir {
		t.Fatalf("IsDir: isDir=%v errno=%v", isDir, errno)
	}
	ts := time.Unix(1700000000, 0).UnixNano()
	if errno := f.Utimens(ts, ts); errno != 0 {
		t.Fatalf("file.Utimens: %v", errno)
	}

	// Replacing the underlying path invalidates fd-level Utimens via SameFile check.
	if errno := tfs.Unlink("sub/data.txt"); errno != 0 {
		t.Fatalf("Unlink: %v", errno)
	}
	if err := os.WriteFile(filepath.Join(dir, "sub", "data.txt"), []byte("new"), 0o600); err != nil {
		t.Fatalf("recreate file: %v", err)
	}
	if errno := f.Utimens(ts+1e9, ts+1e9); errno != experimentalsys.EACCES {
		t.Fatalf("replaced file.Utimens: got %v, want EACCES", errno)
	}
	_ = f.Close()

	// Append open, Rename, Symlink, Readlink, and non-following Utimens on symlink.
	af, errno := tfs.OpenFile("sub/data.txt", experimentalsys.O_WRONLY|experimentalsys.O_APPEND, 0)
	if errno != 0 {
		t.Fatalf("OpenFile append: %v", errno)
	}
	_ = af.Close()
	if errno := tfs.Rename("sub/data.txt", "sub/renamed.txt"); errno != 0 {
		t.Fatalf("Rename: %v", errno)
	}
	if errno := tfs.Symlink("renamed.txt", "sub/link.txt"); errno != 0 {
		t.Fatalf("Symlink: %v", errno)
	}
	if target, errno := tfs.Readlink("sub/link.txt"); errno != 0 || target != "renamed.txt" {
		t.Fatalf("Readlink: target=%q errno=%v", target, errno)
	}
	if errno := tfs.UtimensWithFollow("sub/link.txt", ts, ts, false); errno != experimentalsys.ENOTSUP {
		t.Fatalf("UtimensWithFollow(symlink, follow=false): got %v, want ENOTSUP", errno)
	}
	if errno := tfs.Utimens("sub/link.txt", ts, ts); errno != 0 {
		t.Fatalf("Utimens(symlink, follow=true): %v", errno)
	}
	if _, errno := tfs.Readlink("sub/renamed.txt"); errno == 0 {
		t.Fatal("Readlink on non-symlink must fail")
	}
}

func TestConfinedTempFSHardlinkRefusalPreservesBytesAndMetadata(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	tfs, err := NewConfinedTempFS(dir, false, nil)
	if err != nil {
		t.Fatalf("NewConfinedTempFS: %v", err)
	}
	defer func() { _ = tfs.Close() }()

	origPath := filepath.Join(dir, "target.txt")
	if err := os.WriteFile(origPath, []byte("keep-bytes"), 0o600); err != nil {
		t.Fatalf("seed target: %v", err)
	}
	baseTime := time.Unix(1700000100, 0)
	if err := os.Chtimes(origPath, baseTime, baseTime); err != nil {
		t.Fatalf("chtimes baseline: %v", err)
	}
	origInfo, err := os.Stat(origPath)
	if err != nil {
		t.Fatalf("stat baseline: %v", err)
	}
	if err := os.Link(origPath, filepath.Join(dir, "hardlink.txt")); err != nil {
		t.Fatalf("os.Link: %v", err)
	}

	if _, errno := tfs.OpenFile("hardlink.txt", experimentalsys.O_WRONLY, 0); errno != experimentalsys.EACCES {
		t.Fatalf("OpenFile write on hardlink: got %v, want EACCES", errno)
	}
	if errno := tfs.Utimens("hardlink.txt", baseTime.Add(time.Minute).UnixNano(), baseTime.Add(time.Minute).UnixNano()); errno != experimentalsys.EACCES {
		t.Fatalf("Utimens on hardlink: got %v, want EACCES", errno)
	}
	hlf, errno := tfs.OpenFile("hardlink.txt", experimentalsys.O_RDONLY, 0)
	if errno != 0 {
		t.Fatalf("OpenFile read on hardlink: %v", errno)
	}
	if _, errno := hlf.Write([]byte("mutated")); errno != experimentalsys.EACCES {
		t.Fatalf("Write on hardlink fd: got %v, want EACCES", errno)
	}
	_ = hlf.Close()

	assertFileUnchanged(t, origPath, []byte("keep-bytes"), origInfo.ModTime(), "hardlink refusal")
}

func TestConfinedTempFSStaleFreshnessRefusalOnOrdinaryFileAndOpenWritableFD(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	var failFresh bool
	tfs, err := NewConfinedTempFS(dir, false, func() error {
		if failFresh {
			return errors.New("stale scratch")
		}
		return nil
	})
	if err != nil {
		t.Fatalf("NewConfinedTempFS: %v", err)
	}
	defer func() { _ = tfs.Close() }()

	if errno := tfs.Mkdir("sub", 0); errno != 0 {
		t.Fatalf("Mkdir(sub): %v", errno)
	}
	if errno := tfs.Symlink("ordinary.txt", "sub/link.txt"); errno != 0 {
		t.Fatalf("Symlink: %v", errno)
	}

	// Open an ordinary non-hard-linked writable regular file and confirm mutations succeed before revocation.
	wf, errno := tfs.OpenFile("sub/ordinary.txt", experimentalsys.O_RDWR|experimentalsys.O_CREAT|experimentalsys.O_TRUNC, 0)
	if errno != 0 {
		t.Fatalf("OpenFile ordinary writable: %v", errno)
	}
	defer func() { _ = wf.Close() }()
	if _, errno := wf.Write([]byte("initial")); errno != 0 {
		t.Fatalf("control Write before revocation: %v", errno)
	}
	controlTS := time.Unix(1700000200, 0).UnixNano()
	if errno := tfs.Utimens("sub/ordinary.txt", controlTS, controlTS); errno != 0 {
		t.Fatalf("control Utimens before revocation: %v", errno)
	}

	ordinaryPath := filepath.Join(dir, "sub", "ordinary.txt")
	origInfo, err := os.Stat(ordinaryPath)
	if err != nil {
		t.Fatalf("stat ordinary baseline: %v", err)
	}
	subDir, errno := tfs.OpenFile("sub", experimentalsys.O_RDONLY, 0)
	if errno != 0 {
		t.Fatalf("OpenFile(sub): %v", errno)
	}
	defer func() { _ = subDir.Close() }()
	if entries, errno := subDir.Readdir(-1); errno != 0 || len(entries) == 0 {
		t.Fatalf("control Readdir(sub): len=%d errno=%v", len(entries), errno)
	}

	// Revoke freshness and verify both path-level ops and the already-open writable regular fd fail closed.
	failFresh = true
	newTS := time.Unix(1700000900, 0).UnixNano()
	if _, errno := tfs.Stat("sub/ordinary.txt"); errno != experimentalsys.EACCES {
		t.Fatalf("stale Stat: got %v, want EACCES", errno)
	}
	if _, errno := tfs.Lstat("sub/ordinary.txt"); errno != experimentalsys.EACCES {
		t.Fatalf("stale Lstat: got %v, want EACCES", errno)
	}
	if errno := tfs.Mkdir("sub2", 0); errno != experimentalsys.EACCES {
		t.Fatalf("stale Mkdir: got %v, want EACCES", errno)
	}
	if errno := tfs.Rmdir("sub/ordinary.txt"); errno != experimentalsys.EACCES {
		t.Fatalf("stale Rmdir: got %v, want EACCES", errno)
	}
	if errno := tfs.Rename("sub/ordinary.txt", "sub/moved.txt"); errno != experimentalsys.EACCES {
		t.Fatalf("stale Rename: got %v, want EACCES", errno)
	}
	if _, errno := tfs.Readlink("sub/link.txt"); errno != experimentalsys.EACCES {
		t.Fatalf("stale Readlink: got %v, want EACCES", errno)
	}
	if errno := tfs.Symlink("a", "b"); errno != experimentalsys.EACCES {
		t.Fatalf("stale Symlink: got %v, want EACCES", errno)
	}
	if errno := tfs.Utimens("sub/ordinary.txt", newTS, newTS); errno != experimentalsys.EACCES {
		t.Fatalf("stale Utimens: got %v, want EACCES", errno)
	}

	buf := make([]byte, 8)
	if _, errno := wf.Write([]byte("overwrite")); errno != experimentalsys.EACCES {
		t.Fatalf("stale open writable fd.Write: got %v, want EACCES", errno)
	}
	if _, errno := wf.Pwrite([]byte("patch"), 0); errno != experimentalsys.EACCES {
		t.Fatalf("stale open writable fd.Pwrite: got %v, want EACCES", errno)
	}
	if errno := wf.Truncate(0); errno != experimentalsys.EACCES {
		t.Fatalf("stale open writable fd.Truncate: got %v, want EACCES", errno)
	}
	if errno := wf.Utimens(newTS, newTS); errno != experimentalsys.EACCES {
		t.Fatalf("stale open writable fd.Utimens: got %v, want EACCES", errno)
	}
	if _, errno := wf.Stat(); errno != experimentalsys.EACCES {
		t.Fatalf("stale open writable fd.Stat: got %v, want EACCES", errno)
	}
	if _, errno := wf.Read(buf); errno != experimentalsys.EACCES {
		t.Fatalf("stale open writable fd.Read: got %v, want EACCES", errno)
	}
	if _, errno := wf.Pread(buf, 0); errno != experimentalsys.EACCES {
		t.Fatalf("stale open writable fd.Pread: got %v, want EACCES", errno)
	}
	if _, errno := wf.Seek(0, io.SeekStart); errno != experimentalsys.EACCES {
		t.Fatalf("stale open writable fd.Seek: got %v, want EACCES", errno)
	}
	if errno := wf.Sync(); errno != experimentalsys.EACCES {
		t.Fatalf("stale open writable fd.Sync: got %v, want EACCES", errno)
	}
	if _, errno := subDir.Readdir(-1); errno != experimentalsys.EACCES {
		t.Fatalf("stale dir.Readdir: got %v, want EACCES", errno)
	}

	assertFileUnchanged(t, ordinaryPath, []byte("initial"), origInfo.ModTime(), "stale freshness refusal")
}

func TestConfinedTempFSReadOnlyRefusalPreservesBytesAndMetadata(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	filePath := filepath.Join(dir, "readonly.txt")
	if err := os.WriteFile(filePath, []byte("immutable"), 0o600); err != nil {
		t.Fatalf("seed readonly file: %v", err)
	}
	baseTime := time.Unix(1700000300, 0)
	if err := os.Chtimes(filePath, baseTime, baseTime); err != nil {
		t.Fatalf("chtimes baseline: %v", err)
	}
	origInfo, err := os.Stat(filePath)
	if err != nil {
		t.Fatalf("stat baseline: %v", err)
	}

	roFS, err := NewConfinedTempFS(dir, true, nil)
	if err != nil {
		t.Fatalf("NewConfinedTempFS(readOnly): %v", err)
	}
	defer func() { _ = roFS.Close() }()

	newTS := baseTime.Add(time.Hour).UnixNano()
	if _, errno := roFS.OpenFile("readonly.txt", experimentalsys.O_WRONLY, 0); errno != experimentalsys.EROFS {
		t.Fatalf("ro OpenFile write: got %v, want EROFS", errno)
	}
	if errno := roFS.Mkdir("rodir", 0); errno != experimentalsys.EROFS {
		t.Fatalf("ro Mkdir: got %v, want EROFS", errno)
	}
	if errno := roFS.Rmdir("readonly.txt"); errno != experimentalsys.EROFS {
		t.Fatalf("ro Rmdir: got %v, want EROFS", errno)
	}
	if errno := roFS.Rename("readonly.txt", "x.txt"); errno != experimentalsys.EROFS {
		t.Fatalf("ro Rename: got %v, want EROFS", errno)
	}
	if errno := roFS.Symlink("a", "s"); errno != experimentalsys.EROFS {
		t.Fatalf("ro Symlink: got %v, want EROFS", errno)
	}
	if errno := roFS.Utimens("readonly.txt", newTS, newTS); errno != experimentalsys.EROFS {
		t.Fatalf("ro Utimens: got %v, want EROFS", errno)
	}
	rof, errno := roFS.OpenFile("readonly.txt", experimentalsys.O_RDONLY, 0)
	if errno != 0 {
		t.Fatalf("ro OpenFile read: %v", errno)
	}
	if _, errno := rof.Write([]byte("x")); errno != experimentalsys.EROFS {
		t.Fatalf("ro fd.Write: got %v, want EROFS", errno)
	}
	if _, errno := rof.Pwrite([]byte("x"), 0); errno != experimentalsys.EROFS {
		t.Fatalf("ro fd.Pwrite: got %v, want EROFS", errno)
	}
	if errno := rof.Truncate(0); errno != experimentalsys.EROFS {
		t.Fatalf("ro fd.Truncate: got %v, want EROFS", errno)
	}
	if errno := rof.Utimens(newTS, newTS); errno != experimentalsys.EROFS {
		t.Fatalf("ro fd.Utimens: got %v, want EROFS", errno)
	}
	if errno := rof.Sync(); errno != 0 {
		t.Fatalf("ro fd.Sync: got %v, want 0", errno)
	}
	_ = rof.Close()

	assertFileUnchanged(t, filePath, []byte("immutable"), origInfo.ModTime(), "read-only refusal")
}

func TestViewGateAndControlBridgeEdgeContracts(t *testing.T) {
	t.Parallel()

	var nilGate *ViewGate
	if !nilGate.Active() {
		t.Fatal("nil ViewGate must report active")
	}
	nilGate.OnActivate(func() { t.Fatal("nil ViewGate.OnActivate must not run") })
	if nilGate.Activate() {
		t.Fatal("nil ViewGate.Activate must return false")
	}

	var nilAcct *ExecutionAccounting
	if nilAcct.OpenWriteDescriptors() != 0 {
		t.Fatal("nil ExecutionAccounting.OpenWriteDescriptors must be 0")
	}

	gate := NewViewGate()
	gate.OnActivate(nil)
	if !gate.Activate() {
		t.Fatal("first Activate must return true")
	}
	ranImmediate := false
	gate.OnActivate(func() { ranImmediate = true })
	if !ranImmediate {
		t.Fatal("OnActivate on already-active gate must run immediately")
	}

	stoppedGate := NewViewGate()
	latch := NewStopLatch(nil)
	latch.Trigger(TerminalStop{Code: policycode.PythonCancelled, Reason: "timed out"})
	stoppedBridge := newControlBridgeFS(stoppedGate, nil, nil, latch)
	if _, errno := stoppedBridge.OpenFile(GuestActivateFile, experimentalsys.O_RDONLY, 0); errno != experimentalsys.EACCES {
		t.Fatalf("stopped control bridge OpenFile: got %v, want EACCES", errno)
	}
	if stoppedGate.Active() {
		t.Fatal("refused activation on stopped bridge must leave ViewGate closed")
	}

	bridgeGate := NewViewGate()
	bridge := newControlBridgeFS(bridgeGate, nil, nil, nil)
	if _, errno := bridge.OpenFile("bad\x00", experimentalsys.O_RDONLY, 0); errno != experimentalsys.EINVAL {
		t.Fatalf("control bridge null byte: got %v, want EINVAL", errno)
	}
	if _, errno := bridge.OpenFile("/abs", experimentalsys.O_RDONLY, 0); errno != experimentalsys.EPERM {
		t.Fatalf("control bridge abs path: got %v, want EPERM", errno)
	}
	if _, errno := bridge.OpenFile("a/../..", experimentalsys.O_RDONLY, 0); errno != experimentalsys.EPERM {
		t.Fatalf("control bridge parent traversal: got %v, want EPERM", errno)
	}
	if _, errno := bridge.OpenFile(".", experimentalsys.O_WRONLY, 0); errno != experimentalsys.EACCES {
		t.Fatalf("control bridge write dir: got %v, want EACCES", errno)
	}
	if _, errno := bridge.OpenFile("missing", experimentalsys.O_RDONLY, 0); errno != experimentalsys.ENOENT {
		t.Fatalf("control bridge missing entry: got %v, want ENOENT", errno)
	}
	if _, errno := bridge.Stat("bad\x00"); errno != experimentalsys.EINVAL {
		t.Fatalf("control bridge Stat invalid: got %v, want EINVAL", errno)
	}
	dirStat, errno := bridge.Lstat(".")
	if errno != 0 || !dirStat.Mode.IsDir() {
		t.Fatalf("control bridge Lstat(.): st=%+v errno=%v", dirStat, errno)
	}
	actStat, errno := bridge.Stat(GuestActivateFile)
	if errno != 0 || actStat.Mode.IsDir() {
		t.Fatalf("control bridge Stat(activate): st=%+v errno=%v", actStat, errno)
	}
	if _, errno := bridge.Stat(GuestActivateFile + "/"); errno != experimentalsys.ENOTDIR {
		t.Fatalf("control bridge Stat(activate/): got %v, want ENOTDIR", errno)
	}
	if _, errno := bridge.Stat("missing"); errno != experimentalsys.ENOENT {
		t.Fatalf("control bridge Stat(missing): got %v, want ENOENT", errno)
	}
	if errno := bridge.Mkdir("x", 0); errno != experimentalsys.EROFS {
		t.Fatalf("control bridge Mkdir: got %v, want EROFS", errno)
	}
	if errno := bridge.Unlink("x"); errno != experimentalsys.EROFS {
		t.Fatalf("control bridge Unlink: got %v, want EROFS", errno)
	}
	if errno := bridge.Rmdir("x"); errno != experimentalsys.EROFS {
		t.Fatalf("control bridge Rmdir: got %v, want EROFS", errno)
	}
	if errno := bridge.Rename("a", "b"); errno != experimentalsys.EROFS {
		t.Fatalf("control bridge Rename: got %v, want EROFS", errno)
	}
	if bridgeGate.Active() {
		t.Fatal("refused opens, stats, and read-only mutations must leave ViewGate closed")
	}

	dirFile := controlBridgeDirFile{}
	dirDev, errno := dirFile.Dev()
	if errno != 0 || dirDev != dirStat.Dev {
		t.Fatalf("controlBridgeDirFile.Dev: got (%d, %v), want %d", dirDev, errno, dirStat.Dev)
	}
	dirIno, errno := dirFile.Ino()
	if errno != 0 || dirIno != dirStat.Ino {
		t.Fatalf("controlBridgeDirFile.Ino: got (%d, %v), want %d", dirIno, errno, dirStat.Ino)
	}

	eofFile := activateEOFFile{}
	eofDev, errno := eofFile.Dev()
	if errno != 0 || eofDev != actStat.Dev {
		t.Fatalf("activateEOFFile.Dev: got (%d, %v), want %d", eofDev, errno, actStat.Dev)
	}
	eofIno, errno := eofFile.Ino()
	if errno != 0 || eofIno != actStat.Ino {
		t.Fatalf("activateEOFFile.Ino: got (%d, %v), want %d", eofIno, errno, actStat.Ino)
	}
	if eofIno == dirIno {
		t.Fatalf("activate file and control bridge directory must have distinct inodes (%d)", eofIno)
	}
	if _, errno := eofFile.Seek(1, io.SeekStart); errno != experimentalsys.EINVAL {
		t.Fatalf("activateEOFFile.Seek non-zero: got %v, want EINVAL", errno)
	}

	placeholder := preopenPlaceholderDirFile{}
	phStat, errno := placeholder.Stat()
	if errno != 0 || !phStat.Mode.IsDir() {
		t.Fatalf("preopenPlaceholderDirFile.Stat: st=%+v errno=%v", phStat, errno)
	}
	if dev, errno := placeholder.Dev(); errno != 0 || dev != phStat.Dev {
		t.Fatalf("preopenPlaceholderDirFile.Dev: got (%d, %v), want %d", dev, errno, phStat.Dev)
	}
	if ino, errno := placeholder.Ino(); errno != 0 || ino != phStat.Ino {
		t.Fatalf("preopenPlaceholderDirFile.Ino: got (%d, %v), want %d", ino, errno, phStat.Ino)
	}
	if _, errno := placeholder.Readdir(-1); errno != experimentalsys.EACCES {
		t.Fatalf("preopenPlaceholderDirFile.Readdir: got %v, want EACCES", errno)
	}
}

func TestWASITimeFlagValidationAndResolution(t *testing.T) {
	t.Parallel()

	//nolint:staticcheck // Deliberately testing nil-context guard.
	if st := wasiTimeStateFromContext(nil); st != nil {
		t.Fatalf("wasiTimeStateFromContext(nil): got %+v, want nil", st)
	}
	if !validateWASILookupFlags(0) || !validateWASILookupFlags(wasiLookupSymlinkFollow) {
		t.Fatal("valid WASI lookup flags rejected")
	}
	if validateWASILookupFlags(1 << 4) {
		t.Fatal("unknown WASI lookup flag must be rejected")
	}
	for _, bad := range []uint32{
		1 << 8,
		wasiFstFlagAtim | wasiFstFlagAtimNow,
		wasiFstFlagMtim | wasiFstFlagMtimNow,
	} {
		if validateWASIFstFlags(bad) {
			t.Fatalf("validateWASIFstFlags(%#x) must be false", bad)
		}
		if _, _, ok := resolveWASITimesChecked(NewSystemClock(), 1, 2, bad); ok {
			t.Fatalf("resolveWASITimesChecked(%#x) must fail", bad)
		}
	}

	clk := NewSystemClock()
	a, m, ok := resolveWASITimesChecked(clk, 100, 200, wasiFstFlagAtimNow|wasiFstFlagMtimNow)
	if !ok || a <= 0 || m <= 0 || a != m {
		t.Fatalf("resolveWASITimesChecked(AtimNow|MtimNow): a=%d m=%d ok=%v", a, m, ok)
	}
	a, m, ok = resolveWASITimesChecked(clk, 100, 200, wasiFstFlagAtim|wasiFstFlagMtim)
	if !ok || a != 100 || m != 200 {
		t.Fatalf("resolveWASITimesChecked(Atim|Mtim): a=%d m=%d ok=%v", a, m, ok)
	}
	a, m, ok = resolveWASITimesChecked(clk, 100, 200, 0)
	if !ok || a != experimentalsys.UTIME_OMIT || m != experimentalsys.UTIME_OMIT {
		t.Fatalf("resolveWASITimesChecked(0): a=%d m=%d ok=%v", a, m, ok)
	}
}

func TestInvocationMountValidationAndDefaults(t *testing.T) {
	t.Parallel()

	if IsReservedGuestPath("") || IsReservedGuestPath("relative/path") {
		t.Fatal("empty or relative path must not be reported as reserved")
	}
	if err := validateInvocationMounts([]MountSpec{{GuestPath: "relative"}}); err == nil {
		t.Fatal("relative guest mount path must fail validation")
	}
	if err := validateInvocationMounts([]MountSpec{{GuestPath: GuestControlBridgeMount}}); err == nil {
		t.Fatal("reserved guest mount path must fail validation")
	}
	if err := validateInvocationMounts([]MountSpec{{GuestPath: "/work"}, {GuestPath: "/work"}}); err == nil {
		t.Fatal("duplicate guest mount path must fail validation")
	}

	if _, err := buildDocumentSysMounts(context.Background(), Invocation{
		Mounts: []MountSpec{{GuestPath: "bad"}},
	}, "", nil, nil, nil, nil); err == nil {
		t.Fatal("buildDocumentSysMounts must reject invalid mount")
	}
	if _, err := buildDocumentSysMounts(context.Background(), Invocation{
		Mounts: []MountSpec{{GuestPath: "/work"}},
	}, "", nil, nil, nil, nil); err == nil {
		t.Fatal("buildDocumentSysMounts must reject nil document adapter")
	}
	mounts, err := buildDocumentSysMounts(context.Background(), Invocation{
		Mounts: []MountSpec{{GuestPath: "/work", Adapter: newMemWorkspaceAdapter(nil)}},
	}, "", nil, nil, nil, nil)
	if err != nil {
		t.Fatalf("buildDocumentSysMounts default namespace: %v", err)
	}
	if len(mounts) != 1 || mounts[0].fs.namespace != NamespaceWorkspace {
		t.Fatalf("expected default NamespaceWorkspace, got %+v", mounts)
	}
}

type recordingTempObserver struct {
	reads   []string
	changes []string
}

func (r *recordingTempObserver) Read(path string) { r.reads = append(r.reads, path) }
func (r *recordingTempObserver) Changed(path string, replaced bool) {
	tag := "join:"
	if replaced {
		tag = "replace:"
	}
	r.changes = append(r.changes, tag+path)
}
func (*recordingTempObserver) BeforeWrite(string) error              { return nil }
func (*recordingTempObserver) BeforeMove(string, string, bool) error { return nil }
func (r *recordingTempObserver) Moved(_, _ string, _ bool)           {}
func (r *recordingTempObserver) Removed(_ string, _ bool)            {}

func TestConfinedTempFSOpenDirSkipsObserver(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "sub"), 0o700); err != nil {
		t.Fatalf("mkdir sub: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "sub", "note.txt"), []byte("hi"), 0o600); err != nil {
		t.Fatalf("write note.txt: %v", err)
	}
	tfs, err := NewConfinedTempFS(dir, false, nil)
	if err != nil {
		t.Fatalf("NewConfinedTempFS: %v", err)
	}
	defer func() { _ = tfs.Close() }()
	obs := &recordingTempObserver{}
	tfs.Files = obs

	df, errno := tfs.OpenFile("sub", experimentalsys.O_RDONLY, 0)
	if errno != 0 {
		t.Fatalf("open dir sub: errno=%v", errno)
	}
	_ = df.Close()
	if len(obs.reads) != 0 || len(obs.changes) != 0 {
		t.Fatalf("opening directory reported to observer: reads=%v changes=%v", obs.reads, obs.changes)
	}

	ff, errno := tfs.OpenFile("sub/note.txt", experimentalsys.O_RDONLY, 0)
	if errno != 0 {
		t.Fatalf("open file sub/note.txt: errno=%v", errno)
	}
	_ = ff.Close()
	if len(obs.reads) != 1 || obs.reads[0] != "sub/note.txt" || len(obs.changes) != 0 {
		t.Fatalf("opening regular file reported reads=%v changes=%v", obs.reads, obs.changes)
	}

	// Opening an existing file for append and closing untouched must not report a change.
	af, errno := tfs.OpenFile("sub/note.txt", experimentalsys.O_WRONLY|experimentalsys.O_APPEND, 0)
	if errno != 0 {
		t.Fatalf("open append sub/note.txt: errno=%v", errno)
	}
	_ = af.Close()
	if len(obs.changes) != 0 {
		t.Fatalf("untouched append open reported changes: %v", obs.changes)
	}

	// Writing bytes reports a real change.
	wf, errno := tfs.OpenFile("sub/note.txt", experimentalsys.O_WRONLY|experimentalsys.O_APPEND, 0)
	if errno != 0 {
		t.Fatalf("open append write sub/note.txt: errno=%v", errno)
	}
	if _, errno := wf.Write([]byte("!")); errno != 0 {
		t.Fatalf("write sub/note.txt: errno=%v", errno)
	}
	_ = wf.Close()
	if len(obs.changes) != 1 || obs.changes[0] != "join:sub/note.txt" {
		t.Fatalf("append write reported changes=%v, want [join:sub/note.txt]", obs.changes)
	}

	// Renaming an open file or its parent folder updates subsequent writes to the new name.
	of, errno := tfs.OpenFile("sub/note.txt", experimentalsys.O_WRONLY|experimentalsys.O_APPEND, 0)
	if errno != 0 {
		t.Fatalf("open for rename while open: errno=%v", errno)
	}
	if errno := tfs.Rename("sub/note.txt", "sub/renamed.txt"); errno != 0 {
		t.Fatalf("rename open file: errno=%v", errno)
	}
	if errno := tfs.Rename("sub", "moved"); errno != 0 {
		t.Fatalf("rename parent dir of open file: errno=%v", errno)
	}
	if _, errno := of.Write([]byte("?")); errno != 0 {
		t.Fatalf("write after renames: errno=%v", errno)
	}
	_ = of.Close()
	if got := obs.changes[len(obs.changes)-1]; got != "join:moved/renamed.txt" {
		t.Fatalf("write after renames reported %q, want join:moved/renamed.txt", got)
	}

	// Unlinking or overwriting an open file clears its tracked path so later writes
	// on that handle do not taint the stale path.
	uf, errno := tfs.OpenFile("moved/renamed.txt", experimentalsys.O_WRONLY|experimentalsys.O_APPEND, 0)
	if errno != 0 {
		t.Fatalf("open for unlink test: errno=%v", errno)
	}
	if errno := tfs.Unlink("moved/renamed.txt"); errno != 0 {
		t.Fatalf("unlink open file: errno=%v", errno)
	}
	beforeUnlinkWrite := len(obs.changes)
	if _, errno := uf.Write([]byte("stale")); errno != 0 {
		t.Fatalf("write unlinked handle: errno=%v", errno)
	}
	_ = uf.Close()
	if len(obs.changes) != beforeUnlinkWrite {
		t.Fatalf("write to unlinked handle reported changes: %v", obs.changes[beforeUnlinkWrite:])
	}

	// Overwriting an open file via Rename also clears its tracked path.
	if err := os.WriteFile(filepath.Join(dir, "moved", "src.txt"), []byte("s"), 0o600); err != nil {
		t.Fatalf("write src.txt: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "moved", "dst.txt"), []byte("d"), 0o600); err != nil {
		t.Fatalf("write dst.txt: %v", err)
	}
	df2, errno := tfs.OpenFile("moved/dst.txt", experimentalsys.O_WRONLY|experimentalsys.O_APPEND, 0)
	if errno != 0 {
		t.Fatalf("open dst.txt: errno=%v", errno)
	}
	if errno := tfs.Rename("moved/src.txt", "moved/dst.txt"); errno != 0 {
		t.Fatalf("overwrite dst.txt via Rename: errno=%v", errno)
	}
	beforeOverwriteWrite := len(obs.changes)
	if _, errno := df2.Write([]byte("stale")); errno != 0 {
		t.Fatalf("write overwritten handle: errno=%v", errno)
	}
	_ = df2.Close()
	if len(obs.changes) != beforeOverwriteWrite {
		t.Fatalf("write to overwritten handle reported changes: %v", obs.changes[beforeOverwriteWrite:])
	}
}

func TestOpenFlagsReadsExistingContent(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name  string
		flags OpenFlags
		want  bool
	}{
		{name: "default zero", flags: 0, want: true},
		{name: "read", flags: OpenRead, want: true},
		{name: "read-write", flags: OpenRead | OpenWrite, want: true},
		{name: "read-append", flags: OpenRead | OpenWrite | OpenCreate | OpenAppend, want: true},
		{name: "write-only", flags: OpenWrite, want: false},
		{name: "write-append", flags: OpenWrite | OpenCreate | OpenAppend, want: false},
		{name: "write-truncate", flags: OpenWrite | OpenCreate | OpenTruncate, want: false},
		{name: "read-write-truncate", flags: OpenRead | OpenWrite | OpenCreate | OpenTruncate, want: false},
	}
	for _, tc := range cases {
		if got := tc.flags.ReadsExistingContent(); got != tc.want {
			t.Errorf("%s: ReadsExistingContent() = %v, want %v", tc.name, got, tc.want)
		}
	}
}
