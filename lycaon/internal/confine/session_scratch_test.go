package confine

import (
	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/testutil"
	"os"
	"path/filepath"
	"testing"
)

func TestReadOnlyScratchIdentityAfterAliasResolution(t *testing.T) {
	state := t.TempDir()
	t.Setenv("LYCAON_CONFIG_DIR", state)
	own := enginepaths.SessionScratchUnder(state, "current")
	sibling := enginepaths.SessionScratchUnder(state, "other")
	testutil.FailErr(t, "create sibling", os.MkdirAll(sibling, 0700))
	testutil.FailErr(t, "link assigned folder", os.Symlink(sibling, own))
	if _, err := readOnlyScratchRoot(own); err == nil {
		t.Fatal("session folder alias accepted")
	}
	testutil.FailErr(t, "remove folder alias", os.Remove(own))
	testutil.FailErr(t, "remove sibling", os.Remove(sibling))
	parent := filepath.Dir(own)
	testutil.FailErr(t, "remove scratch parent", os.Remove(parent))
	testutil.FailErr(t, "link scratch parent", os.Symlink(t.TempDir(), parent))
	if _, err := readOnlyScratchRoot(own); err == nil {
		t.Fatal("redirected scratch parent accepted")
	}
}
