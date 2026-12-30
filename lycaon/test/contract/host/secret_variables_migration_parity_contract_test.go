package contract

import (
	"database/sql"
	"fmt"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/db/migrations"
	"github.com/lycaon/lycaon/internal/secretmatch"
	contractcheck "github.com/lycaon/lycaon/test/contract/internal/check"
	_ "modernc.org/sqlite"
)

func TestSecretVariablesMigrationNamingParityWithCreationContract(t *testing.T) {
	t.Parallel()
	db, err := sql.Open("sqlite", ":memory:")
	contractcheck.FailErr(t, "open memory sqlite", err)
	defer db.Close()

	_, err = db.ExecContext(t.Context(), `
CREATE TABLE managed_secrets (
	id TEXT PRIMARY KEY,
	project_id TEXT NOT NULL,
	scope TEXT NOT NULL,
	chat_session_id TEXT,
	name TEXT NOT NULL,
	origin TEXT NOT NULL,
	created_at TEXT NOT NULL
);`)
	contractcheck.FailErr(t, "create pre-migration managed_secrets", err)

	labels := []string{
		"Grafana admin password",
		"Grafana admin password",
		"Path",
		"Git password",
		"2fa token",
		"  api-key / prod!!  ",
		"日本語パスワード",
		"café key",
		"IFS",
		"HTTP_PROXY",
	}
	// Truncated prefixed collision vector: stem has length 58 with '_' at index 56,
	// so after 1024 stem collisions "SECRET_"+stem (len 65) truncates at 64 to a
	// trailing '_' that must be trimmed before checking collisions.
	truncatedPrefixed := strings.Repeat("A", 56) + "_B"
	for range 1026 {
		labels = append(labels, truncatedPrefixed)
	}
	for i, label := range labels {
		_, err = db.ExecContext(t.Context(),
			`INSERT INTO managed_secrets (id, project_id, scope, chat_session_id, name, origin, created_at) VALUES (?, 'proj-1', 'project', NULL, ?, 'settings', ?)`,
			fmt.Sprintf("sec-%04d", i), label, fmt.Sprintf("2026-12-02T%02d:%02d:%02dZ", i/3600, (i/60)%60, i%60),
		)
		contractcheck.FailErr(t, "seed row", err)
	}

	tx, err := db.BeginTx(t.Context(), nil)
	contractcheck.FailErr(t, "begin tx", err)
	contractcheck.FailErr(t, "apply SecretVariables migration", migrations.SecretVariables().Apply(t.Context(), tx))
	contractcheck.FailErr(t, "commit tx", tx.Commit())

	seenCreation := map[string]bool{}
	sawTrimmedPrefixed := false
	wantTrimmedPrefixed := "SECRET_" + strings.Repeat("A", 56)
	for i, label := range labels {
		var gotMigration string
		err = db.QueryRowContext(t.Context(), `SELECT variable FROM managed_secrets WHERE id = ?`, fmt.Sprintf("sec-%04d", i)).Scan(&gotMigration)
		contractcheck.FailErr(t, "query backfilled variable", err)
		gotCreation, _ := secretmatch.DeriveUniqueSecretVariableName(label, func(cand string) bool {
			return seenCreation[cand]
		})
		seenCreation[gotCreation] = true
		if gotMigration != gotCreation {
			t.Fatalf("row %d label %q: migration derived %q, creation contract derived %q", i, label, gotMigration, gotCreation)
		}
		if gotMigration == wantTrimmedPrefixed {
			sawTrimmedPrefixed = true
		}
	}
	if !sawTrimmedPrefixed {
		t.Fatalf("expected truncated prefixed collision vector to produce %q", wantTrimmedPrefixed)
	}
}
