package backup_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/approvals"
	"github.com/lycaon/lycaon/internal/backup"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/detectionpack"
	"github.com/lycaon/lycaon/internal/hostresources"
	"github.com/lycaon/lycaon/internal/scan/output"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testutil"
)

// What a person set up on the device beyond the settings files comes back.
func TestBackupReturnsTheRulesOfTheDevice(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	dbPath := filepath.Join(root, "store.db")
	sqlDB := testdbfixture.OpenPath(t, dbPath)
	files := []string{
		filepath.Join(root, "ask-triggers", "mine.yaml"),
		filepath.Join(detectionpack.DevicePacksDir(root), "my-pack", detectionpack.PackManifestFile),
		filepath.Join(detectionpack.DevicePacksDir(root), "my-pack", detectionpack.PackRulesDir, "rule.yml"),
		detectionpack.DeviceStatePath(root),
		detectionpack.DeviceActionSemanticsPath(root),
		approvals.UserConsequenceBandPath(root),
		hostresources.UserCatalogPath(root),
		output.MapperPath(root, "mine"),
		filepath.Join(root, "source-scope.yaml"),
	}
	for _, path := range files {
		testutil.FailErr(t, "create folder", os.MkdirAll(filepath.Dir(path), 0o700))
		testutil.FailErr(t, "write device rule", os.WriteFile(path, []byte("# "+path+"\n"), 0o600))
	}
	raw, _, err := createArchive(t, t.Context(), backup.CreateOpts{
		ConfigDir: root, SQLDB: sqlDB, DBPath: dbPath, AppVersion: "test", SchemaUserVersion: db.SchemaVersion,
	})
	testutil.FailErr(t, "create backup", err)
	for _, path := range files {
		testutil.FailErr(t, "lose device rule", os.Remove(path))
	}
	_, err = backup.Stage(t.Context(), backup.StageOpts{
		ConfigDir: root, ArchivePath: archivePath(t, raw), SQLDB: sqlDB, SchemaVersion: db.SchemaVersion,
	})
	testutil.FailErr(t, "stage restore", err)
	testutil.FailErr(t, "close store", sqlDB.Close())
	testutil.FailErr(t, "restore", backup.ApplyPending(t.Context(), root))
	for _, path := range files {
		if got, err := os.ReadFile(path); err != nil || string(got) != "# "+path+"\n" {
			t.Errorf("%s did not come back: %q, %v", filepath.Base(path), got, err)
		}
	}
}
