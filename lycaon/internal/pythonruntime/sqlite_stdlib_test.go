package pythonruntime

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
	w "github.com/tetratelabs/wazero/experimental/sys"
)

func TestSQLiteVerifiedStdlib(t *testing.T) {
	root := t.TempDir()
	source := []byte("image source")
	installed := []byte("trusted assembled source")
	cache := "python3.12/sqlite3/__pycache__/dbapi2.cpython-312.pyc"
	ordinary := "python3.12/sqlite3/__pycache__/__init__.cpython-312.pyc"
	testutil.FailErr(t, "create stdlib", os.MkdirAll(filepath.Dir(filepath.Join(root, cache)), 0700))
	for _, name := range []string{sqliteModulePath, cache, ordinary} {
		testutil.FailErr(t, "write image", os.WriteFile(filepath.Join(root, name), source, 0600))
	}
	bundle, err := LoadBundledEngineManifest()
	testutil.FailErr(t, "load manifest", err)
	if bundle.Image == nil {
		t.Fatal("expected packaged image")
	}
	image := &verifiedImage{imageDir: root, manifest: &ImageManifest{ImageID: bundle.Image.ImageID, Interpreter: InterpreterSpec{StdlibPath: "."}}}
	manifestPath := filepath.Join(root, "image-manifest.json")
	testutil.FailErr(t, "write manifest", os.WriteFile(manifestPath, []byte("{}"), 0600))
	digest, err := HashFile(manifestPath)
	testutil.FailErr(t, "digest fixture", err)
	pin := *bundle.Image
	pin.ManifestSHA256 = digest
	if assembleSQLite(image, &pin, nil) != nil {
		t.Fatal("unsupported module bytes admitted")
	}
	mount := sqliteStdlib{newHostDirSysFS(root, true), installed}
	for _, name := range []string{cache, "./" + cache, "python3.12/../" + cache} {
		if _, e := mount.Stat(name); e != w.ENOENT {
			t.Fatal("cache stat", name, e)
		}
		if _, e := mount.Lstat(name); e != w.ENOENT {
			t.Fatal("cache lstat", name, e)
		}
		if _, e := mount.OpenFile(name, 0, 0); e != w.ENOENT {
			t.Fatal("cache read", name, e)
		}
	}
	for name, want := range map[string][]byte{ordinary: source, sqliteModulePath: installed, "./" + sqliteModulePath: installed} {
		for _, flags := range []w.Oflag{w.O_RDWR, w.O_CREAT, w.O_TRUNC, w.O_APPEND, w.O_WRONLY} {
			if _, e := mount.OpenFile(name, flags, 0600); e != w.EROFS {
				t.Fatal("writable", name, e)
			}
		}
		f, e := mount.OpenFile(name, 0, 0)
		if e != 0 {
			t.Fatal("read", name, e)
		}
		st, e := mount.Stat(name)
		opened, errNo := f.Stat()
		if e != 0 || errNo != 0 || st.Size != int64(len(want)) || st != opened {
			t.Fatal("stat", name, st, opened)
		}
		buf := make([]byte, len(want)+1)
		if n, e := f.Pread(buf, 1); e != 0 || !bytes.Equal(buf[:n], want[1:]) {
			t.Fatal("pread", name, e)
		}
		if n, e := f.Read(buf); e != 0 || !bytes.Equal(buf[:n], want) {
			t.Fatal("read", name, e)
		}
		if n, e := f.Seek(-1, io.SeekEnd); e != 0 || n != st.Size-1 {
			t.Fatal("seek", name, e)
		}
		if n, e := f.Read(buf); e != 0 || !bytes.Equal(buf[:n], want[len(want)-1:]) {
			t.Fatal("tail", name, e)
		}
		other, e := mount.OpenFile(name, 0, 0)
		if e != 0 {
			t.Fatal("reopen", name, e)
		}
		if n, e := other.Read(buf); e != 0 || !bytes.Equal(buf[:n], want) {
			t.Fatal("independent offset", name, e)
		}
		if e := other.Close(); e != 0 {
			t.Fatal("close second reader", name, e)
		}
		if e := f.Close(); e != 0 {
			t.Fatal("close", name, e)
		}
		original, err := os.ReadFile(filepath.Join(root, name))
		testutil.FailErr(t, "inspect original", err)
		if !bytes.Equal(original, source) {
			t.Fatal("image modified", name)
		}
	}
}

func TestExtensionDirectoryEmptyReadOnly(t *testing.T) {
	dir := extensionDirectory()
	st, e := dir.Stat(".")
	if e != 0 || !st.Mode.IsDir() {
		t.Fatalf("stat root: st=%+v errno=%v", st, e)
	}
	lst, e := dir.Lstat(".")
	if e != 0 || lst != st {
		t.Fatalf("lstat root: lst=%+v errno=%v", lst, e)
	}
	if _, e := dir.Stat("missing"); e != w.ENOENT {
		t.Fatalf("stat missing: errno=%v", e)
	}
	if _, e := dir.OpenFile("missing", 0, 0); e != w.ENOENT {
		t.Fatalf("open missing: errno=%v", e)
	}
	if _, e := dir.OpenFile("probe", w.O_WRONLY|w.O_CREAT, 0o600); e != w.EROFS {
		t.Fatalf("open writable: errno=%v", e)
	}
	if e := dir.Mkdir("sub", 0o700); e != w.EROFS {
		t.Fatalf("mkdir: errno=%v", e)
	}
	if e := dir.Unlink("a"); e != w.EROFS {
		t.Fatalf("unlink: errno=%v", e)
	}
	if e := dir.Rmdir("a"); e != w.EROFS {
		t.Fatalf("rmdir: errno=%v", e)
	}
	if e := dir.Rename("a", "b"); e != w.EROFS {
		t.Fatalf("rename: errno=%v", e)
	}
	f, e := dir.OpenFile(".", 0, 0)
	if e != 0 {
		t.Fatalf("open root: errno=%v", e)
	}
	defer func() { _ = f.Close() }()
	if isDir, e := f.IsDir(); e != 0 || !isDir {
		t.Fatalf("isDir=%v errno=%v", isDir, e)
	}
	if _, e := f.Dev(); e != 0 {
		t.Fatalf("dev errno=%v", e)
	}
	if _, e := f.Ino(); e != 0 {
		t.Fatalf("ino errno=%v", e)
	}
	if fst, e := f.Stat(); e != 0 || fst != st {
		t.Fatalf("file stat: %+v errno=%v", fst, e)
	}
	if entries, e := f.Readdir(16); e != 0 || len(entries) != 0 {
		t.Fatalf("readdir: entries=%v errno=%v", entries, e)
	}
	if pos, e := f.Seek(0, io.SeekStart); e != 0 || pos != 0 {
		t.Fatalf("seek start: pos=%d errno=%v", pos, e)
	}
	if _, e := f.Seek(1, io.SeekStart); e != w.EINVAL {
		t.Fatalf("seek invalid: errno=%v", e)
	}
}
