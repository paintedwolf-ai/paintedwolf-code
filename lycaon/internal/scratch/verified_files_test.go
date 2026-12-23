package scratch_test

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/scratch"
	"github.com/lycaon/lycaon/internal/testutil"
)

const storedBody = "original"

type storedFixture struct {
	file  scratch.StoredFile
	path  string
	reads int
}

func newStoredFixture(t *testing.T) *storedFixture {
	t.Helper()
	dir := t.TempDir()
	f := &storedFixture{path: filepath.Join(dir, "body.txt")}
	testutil.FailErr(t, "write the stored file", os.WriteFile(f.path, []byte(storedBody), 0o444))
	sum := sha256.Sum256([]byte(storedBody))
	f.file = scratch.StoredFile{
		SessionID: "s1", OutputDir: dir, Rel: "body.txt", Content: "c1", Size: int64(len(storedBody)),
		Matches: func(digest string) bool {
			f.reads++
			return digest == hex.EncodeToString(sum[:])
		},
	}
	return f
}

// A file that no longer is what the host wrote is never called intact, also
// when it was found intact before.
func TestStoredFileIsIntactOnlyAsWritten(t *testing.T) {
	replace := func(t *testing.T, path, body string) {
		t.Helper()
		next := path + ".next"
		testutil.FailErr(t, "write a replacement", os.WriteFile(next, []byte(body), 0o444))
		testutil.FailErr(t, "swap it in", os.Rename(next, path))
	}
	for name, damage := range map[string]func(*testing.T, string){
		"same size and modification time": func(t *testing.T, path string) {
			before, err := os.Lstat(path)
			testutil.FailErr(t, "stat before", err)
			testutil.FailErr(t, "open for writing", os.Chmod(path, 0o600))
			testutil.FailErr(t, "overwrite", os.WriteFile(path, []byte("TAMPERED"), 0o600))
			testutil.FailErr(t, "restore the time", os.Chtimes(path, before.ModTime(), before.ModTime()))
			testutil.FailErr(t, "restore the mode", os.Chmod(path, 0o444))
		},
		"another file": func(t *testing.T, path string) { replace(t, path, "REPLACED") },
		"another size": func(t *testing.T, path string) { replace(t, path, "longer than before") },
		"writable":     func(t *testing.T, path string) { testutil.FailErr(t, "chmod", os.Chmod(path, 0o644)) },
		"missing":      func(t *testing.T, path string) { testutil.FailErr(t, "remove", os.Remove(path)) },
		"a link to the same bytes": func(t *testing.T, path string) {
			testutil.FailErr(t, "move away", os.Rename(path, path+".real"))
			testutil.FailErr(t, "link", os.Symlink(filepath.Base(path)+".real", path))
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newStoredFixture(t)
			verified := scratch.NewVerifiedFiles()
			if !verified.Intact(f.file, false) {
				t.Fatal("the file as written is not intact")
			}
			damage(t, f.path)
			if verified.Intact(f.file, false) {
				t.Fatal("a damaged file is called intact")
			}
		})
	}
}

func TestUnchangedStoredFileIsReadOnce(t *testing.T) {
	f := newStoredFixture(t)
	verified := scratch.NewVerifiedFiles()
	expect := func(why string, reread bool, reads int) {
		t.Helper()
		if !verified.Intact(f.file, reread) || f.reads != reads {
			t.Fatalf("%s: read %d times, want %d", why, f.reads, reads)
		}
	}
	expect("first use", false, 1)
	expect("unchanged", false, 1)
	expect("asked to read", true, 2)
	verified.Forget("s1", "body.txt")
	expect("file forgotten", false, 3)
	verified.ForgetSession("s1")
	expect("session forgotten", false, 4)
	f.file.Content = "c2"
	expect("other content stored", false, 5)
}
