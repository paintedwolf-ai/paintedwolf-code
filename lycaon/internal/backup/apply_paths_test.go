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

func TestRetainedLinksStayInTheirTreeAcrossDepths(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	const tree = "worker-branches/0123456789abcdef/job"
	base := filepath.Join(root, tree)
	testutil.FailErr(t, "seed checkout", os.MkdirAll(filepath.Join(base, "src", "bin"), 0o700))
	testutil.FailErr(t, "link outside", os.Symlink(t.TempDir(), filepath.Join(base, "alias")))
	for _, prefix := range []string{"", "src/", "src/bin/"} {
		rel := tree + "/" + prefix + "entry"
		up := strings.Repeat("../", strings.Count(prefix, "/"))
		if err := validateSymlinkTarget(root, rel, []byte(up+"missing")); err != nil {
			t.Fatalf("confined link from %s: %v", rel, err)
		}
		for _, target := range []string{"../sibling", "alias/file", "alias/../file", "missing/../../file", `..\outside`} {
			if err := validateSymlinkTarget(root, rel, []byte(up+target)); !errors.Is(err, ErrInvalid) {
				t.Fatalf("link from %s to %s: %v", rel, up+target, err)
			}
		}
	}
}
