package sessions

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/repochange/repochangetest"
	"github.com/lycaon/lycaon/internal/testutil"
)

// Admission must know every credential on disk when it is asked, although the
// watcher reports complete coverage and delivers no event at all.
func TestCredentialAdmissionFindsChangesNoEventReported(t *testing.T) {
	files := credentialFilesFixture(t)
	root := attachCredentialRoot(t, files)
	repochangetest.LossyStream(t, root)
	files.startCredentialIndex()
	t.Cleanup(func() { testutil.FailErr(t, "close index", files.closeCredentialIndex(context.Background())) })
	write := func(rel, value string) {
		t.Helper()
		path := filepath.Join(root, filepath.FromSlash(rel))
		testutil.FailErr(t, "create folder", os.MkdirAll(filepath.Dir(path), 0o700))
		testutil.FailErr(t, "write credential", os.WriteFile(path, []byte("TOKEN="+value+"\n"), 0o600))
	}
	admits := func(change string, want ...string) {
		t.Helper()
		testutil.FailErr(t, "admit after "+change, awaitCredentials(t.Context(), files))
		var got []string
		for _, value := range files.harvest.FileValues("proj-1") {
			if !value.Retired {
				got = append(got, value.Secret())
			}
		}
		slices.Sort(got)
		if !slices.Equal(got, want) {
			t.Fatalf("admission after %s screens %d values, want %d", change, len(got), len(want))
		}
	}

	write("app/.env", "app-value-one-1111")
	write("app/lib/.env", "lib-value-one-2222")
	admits("the first read", "app-value-one-1111", "lib-value-one-2222")
	write("app/.env", "app-value-two-3333")
	admits("a rewrite", "app-value-two-3333", "lib-value-one-2222")
	write("app/new/deep/.env", "new-value-one-4444")
	admits("a new folder", "app-value-two-3333", "lib-value-one-2222", "new-value-one-4444")
	testutil.FailErr(t, "rename folder", os.Rename(filepath.Join(root, "app/new"), filepath.Join(root, "moved")))
	write("moved/deep/.env", "moved-value-one-5555")
	admits("a move", "app-value-two-3333", "lib-value-one-2222", "moved-value-one-5555")
	testutil.FailErr(t, "delete file", os.Remove(filepath.Join(root, "app/.env")))
	admits("a deletion", "lib-value-one-2222", "moved-value-one-5555")
	testutil.FailErr(t, "delete folder", os.RemoveAll(filepath.Join(root, "app/lib")))
	admits("a deleted folder", "moved-value-one-5555")
}
