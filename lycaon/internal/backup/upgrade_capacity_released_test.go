package backup

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestReleasedStoresPreflightWriteBytesBeforeMigration(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	for _, version := range []string{"1.0.0", "1.0.1", "1.0.2-rc1", "1.0.2", "1.0.3-rc1"} {
		t.Run(version, func(t *testing.T) {
			t.Parallel()
			raw, err := os.ReadFile(filepath.Join("..", "..", "testdata", "upgrade-corpus", version, "store.db"))
			testutil.FailErr(t, "read released store "+version, err)
			root := t.TempDir()
			path := filepath.Join(root, "store.db")
			testutil.FailErr(t, "write released store "+version, os.WriteFile(path, raw, 0o600))

			source, err := db.OpenReadOnly(ctx, path)
			testutil.FailErr(t, "open read-only "+version, err)
			defer func() { _ = source.Close() }()

			plan, err := db.PlanUpgrade(ctx, source)
			testutil.FailErr(t, "plan upgrade "+version, err)
			if !plan.Required() {
				t.Fatalf("released store %s unexpectedly requires no upgrade", version)
			}

			var pages, pageBytes uint64
			testutil.FailErr(t, "page_count", source.QueryRowContext(ctx, "PRAGMA page_count").Scan(&pages))
			testutil.FailErr(t, "page_size", source.QueryRowContext(ctx, "PRAGMA page_size").Scan(&pageBytes))
			writes, err := plan.WriteBytes(ctx, source, pages*pageBytes)
			testutil.FailErr(t, "plan.WriteBytes before migration "+version, err)
			if writes == 0 {
				t.Fatalf("released store %s WriteBytes = 0, want > 0", version)
			}

			testutil.FailErr(t, "preflightUpgrade before migration "+version,
				preflightUpgrade(ctx, CreateOpts{ConfigDir: root, DBPath: path, SQLDB: source}, plan, false))
		})
	}
}
