//go:build unix

package app

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/app/persistence"
	"github.com/lycaon/lycaon/internal/app/scanning"
	"github.com/lycaon/lycaon/internal/configdir"
	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestStoragePassRemovesTheWorkOfEarlierBoots(t *testing.T) {
	dir := t.TempDir()
	t.Setenv(configdir.EnvConfigDir, dir)
	ended := filepath.Join(enginepaths.ActionWorkRootUnder(dir), enginepaths.ActionWorkPrefix+"00000000-1")
	testutil.FailErr(t, "create the work of an earlier boot", os.MkdirAll(ended, 0o700))
	database := testdbfixture.OpenPath(t, filepath.Join(dir, "store.db"))
	b := &serveBuilder{scanning: &scanning.Runtime{}, storage: persistence.Runtime{Database: database, Directory: dir, Projects: project.NewSQLRegistry(database)}}
	testutil.FailErr(t, "run the storage pass", reconcileStoreCoupledStorage(b, t.Context()))
	if _, err := os.Stat(ended); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("work of an earlier boot remains: %v", err)
	}
}
