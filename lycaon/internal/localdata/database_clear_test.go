package localdata_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/localdata"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestOfflineClearRemovesOnlyItsOwnGroup(t *testing.T) {
	clearedBy := map[string]string{
		"exports/final.csv": "",
		enginepaths.SessionOutputDirName + "/session/history":    "",
		enginepaths.ScratchDirName + "/unexpected":               localdata.BucketSessionScratch,
		enginepaths.SessionDatabaseDirName + "/session/state.db": localdata.BucketInvestigations,
		enginepaths.SessionDatabaseDirName + "/unknown/pending":  localdata.BucketInvestigations,
	}
	for _, bucket := range []string{localdata.BucketSessionScratch, localdata.BucketInvestigations} {
		t.Run(bucket, func(t *testing.T) {
			root := t.TempDir()
			r, err := localdata.New(root)
			testutil.FailErr(t, "registry", err)
			for name := range clearedBy {
				p := filepath.Join(root, name)
				testutil.FailErr(t, "folder", os.MkdirAll(filepath.Dir(p), 0700))
				testutil.FailErr(t, "seed", os.WriteFile(p, []byte(name), 0600))
			}
			testutil.FailErr(t, "offline clear", r.ClearOne(t.Context(), bucket))
			for name, owner := range clearedBy {
				b, err := os.ReadFile(filepath.Join(root, name))
				if owner != bucket && (err != nil || string(b) != name) || owner == bucket && !os.IsNotExist(err) {
					t.Errorf("clearing %s left %s as %q, error %v", bucket, name, b, err)
				}
			}
		})
	}
}
