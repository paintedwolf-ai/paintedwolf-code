package localdata_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/localdata"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestOfflineClearPreservesOutputAndExports(t *testing.T) {
	root := t.TempDir()
	r, err := localdata.New(root)
	testutil.FailErr(t, "registry", err)
	retained := map[string]bool{
		"exports/final.csv": true,
		enginepaths.SessionOutputDirName + "/session/history":    true,
		enginepaths.ScratchDirName + "/unexpected":               false,
		enginepaths.SessionDatabaseDirName + "/session/state.db": false,
		enginepaths.SessionDatabaseDirName + "/unknown/pending":  false,
	}
	for name := range retained {
		p := filepath.Join(root, name)
		testutil.FailErr(t, "folder", os.MkdirAll(filepath.Dir(p), 0700))
		testutil.FailErr(t, "seed", os.WriteFile(p, []byte(name), 0600))
	}
	testutil.FailErr(t, "offline clear", r.ClearOne(t.Context(), localdata.BucketSessionScratch))
	for name, keep := range retained {
		b, err := os.ReadFile(filepath.Join(root, name))
		if keep && (err != nil || string(b) != name) || !keep && !os.IsNotExist(err) {
			t.Errorf("entry %s retained=%v, error %v", name, keep, err)
		}
	}
}
