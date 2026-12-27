package checkpoint

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

func TestLandingInSharedFolder(t *testing.T) {
	root := os.Getenv("PW_SHARED_FOLDER_FIXTURE")
	if !filepath.IsAbs(root) {
		t.Fatal("provide a fresh project with a group writable shared folder")
	}
	folder := filepath.Join(root, "shared")
	info, err := os.Lstat(folder)
	testutil.FailErr(t, "stat shared folder", err)
	st := info.Sys().(*syscall.Stat_t)
	if !info.IsDir() || int(st.Uid) == os.Geteuid() || int(st.Gid) != os.Getegid() || info.Mode().Perm() != 0570 {
		t.Fatalf("unexpected folder %v", info)
	}
	path := filepath.Join(folder, "child")
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0640)
	testutil.FailErr(t, "create child", err)
	defer func() { _ = os.Remove(path) }()
	_, err = f.WriteString("old")
	testutil.FailErr(t, "write", err)
	testutil.FailErr(t, "close", f.Close())
	for _, commit := range []bool{false, true} {
		tx, err := BeginTransaction(TransactionConfig{Dir: filepath.Join(t.TempDir(), "tx"), ID: "shared"})
		testutil.FailErr(t, "begin", err)
		testutil.FailErr(t, "land", tx.ApplyChanges(t.Context(), map[string]string{"primary": root}, []PlannedChange{writeChange("shared/child", "new")}))
		want := "new"
		if commit {
			err = tx.Commit()
		} else {
			err = tx.Rollback(t.Context())
			want = "old"
		}
		testutil.FailErr(t, "finish", err)
		got, err := os.ReadFile(path)
		if err != nil || string(got) != want {
			t.Fatalf("after commit=%v got %q %v", commit, got, err)
		}
		after, err := os.Lstat(folder)
		if err != nil || !os.SameFile(info, after) || info.Mode() != after.Mode() {
			t.Fatalf("changed shared folder: %v %v", after, err)
		}
	}
}
