package shell

import (
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

func TestPrivateImageNativePath(t *testing.T) {
	if filepath.Separator == '\\' {
		dir := strings.TrimPrefix(t.TempDir(), `\\?\`)
		checkPrivateImage(t, `\\?\`+filepath.Join(dir, "verbatim #50%.sqlite"))
		if _, err := privatePath(`C:\dir\AUX.db`, false, true); err == nil {
			t.Error("accepted reserved device")
		}
	}

	checkPrivateImage(t, filepath.Join(t.TempDir(), "cost #42 %3fmode=rw & 雪.sqlite"))
}

func checkPrivateImage(t *testing.T, path string) {
	t.Helper()
	if _, err := privatePath(path, true, false); Kind(err) != Unreadable {
		t.Fatalf("absent image: %v", err)
	}
	dsn, err := privatePath(path, false, true)
	testutil.FailErr(t, "encode image", err)
	db, err := sql.Open("sqlite", dsn)
	testutil.FailErr(t, "open image", err)
	_, err = db.ExecContext(t.Context(), "CREATE TABLE sample(value); INSERT INTO sample VALUES(27)")
	testutil.FailErr(t, "close writable image", db.Close())
	testutil.FailErr(t, "seed image", err)

	dsn, err = privatePath(path, true, false)
	testutil.FailErr(t, "resolve native image", err)
	ro, err := sql.Open("sqlite", dsn)
	testutil.FailErr(t, "open readonly image", err)
	var n int
	err = ro.QueryRowContext(t.Context(), "SELECT value FROM sample").Scan(&n)
	_, writeErr := ro.ExecContext(t.Context(), "DELETE FROM sample")
	testutil.FailErr(t, "close readonly image", ro.Close())
	testutil.FailErr(t, "read existing row", err)
	if n != 27 || writeErr == nil {
		t.Fatalf("read %d, write %v", n, writeErr)
	}
	// A journal may belong to a writer that is still running. The other two
	// never appear beside a private image.
	for suffix, want := range map[string]ErrorKind{"-journal": Busy, "-wal": Recovery, "-shm": Recovery} {
		testutil.FailErr(t, "stage sidecar", os.WriteFile(path+suffix, []byte{1}, 0600))
		if _, err := privatePath(path, true, false); Kind(err) != want {
			t.Fatalf("sidecar %s: %v", suffix, err)
		}
		testutil.FailErr(t, "remove sidecar", os.Remove(path+suffix))
	}
}
