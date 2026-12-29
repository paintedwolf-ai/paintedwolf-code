package backup

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/localdata"
	gittestsetup "github.com/lycaon/lycaon/internal/testsetup/git"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestMain(m *testing.M) {
	gittestsetup.Enable()
	os.Exit(m.Run())
}

func TestRestoreTransactionRejectsSymlinkDirectory(t *testing.T) {
	t.Parallel()
	config := t.TempDir()
	candidate := filepath.Join(config, localdata.RestoreStagingDirPrefix+"-11111111-1111-1111-1111-111111111111")
	testutil.FailErr(t, "link transaction directory", os.Symlink(t.TempDir(), candidate))
	if _, _, err := validateRestoreTransactionDir(config, candidate, localdata.RestoreStagingDirPrefix); err == nil {
		t.Fatal("symlinked transaction directory accepted")
	}
}

func TestRetainedLinksAreStoredAsTextAndNeverWrittenThrough(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	const tree = "worker-branches/0123456789abcdef/job"
	for _, prefix := range []string{"", "src/", "src/bin/"} {
		rel := tree + "/" + prefix + "entry"
		up := strings.Repeat("../", strings.Count(prefix, "/"))
		for _, target := range []string{up + "missing", "../sibling", "/usr/bin/python3", "nowhere.txt"} {
			if err := validateSymlinkTarget(root, rel, []byte(target)); err != nil {
				t.Fatalf("retained tree link from %s to %s: %v", rel, target, err)
			}
		}
		for _, bad := range [][]byte{nil, []byte("a\x00b"), []byte(strings.Repeat("a", int(maxSymlinkTargetBytes)+1))} {
			if err := validateSymlinkTarget(root, rel, bad); !errors.Is(err, ErrInvalid) {
				t.Fatalf("invalid retained link %q: got %v, want ErrInvalid", bad, err)
			}
		}
	}
	// An archive cannot place an entry beneath another file or symlink entry.
	conflict := map[string]struct{}{
		tree + "/alias":      {},
		tree + "/alias/file": {},
	}
	if err := validateNoPathPrefixConflicts(conflict); !errors.Is(err, ErrInvalid) {
		t.Fatalf("path prefix conflict: got %v, want ErrInvalid", err)
	}
}
