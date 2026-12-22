package db

import (
	"database/sql"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

func assertNoForeignKeyViolations(t *testing.T, reader *sql.DB, version string) {
	t.Helper()
	rows, err := reader.QueryContext(t.Context(), `PRAGMA foreign_key_check`)
	testutil.FailErr(t, "foreign_key_check", err)
	defer func() {
		testutil.FailErr(t, "close fk rows", rows.Close())
	}()
	var fkErrors int
	for rows.Next() {
		fkErrors++
	}
	testutil.FailErr(t, "foreign_key_check rows", rows.Err())
	if fkErrors != 0 {
		t.Fatalf("upgrade from %s left %d foreign key violations", version, fkErrors)
	}
}

func TestReleasedBaselinesUpgradePendingCompactionTables(t *testing.T) {
	ctx := t.Context()
	for _, version := range releasedCorpusStores(t) {
		if version == "candidate" {
			continue
		}
		t.Run(version, func(t *testing.T) {
			path := copyReleasedStore(t, version)
			for boot := 0; boot < 2; boot++ {
				testutil.FailErr(t, "upgrade staged store", UpgradeStaged(ctx, path))
				reader, err := OpenReadOnly(ctx, path)
				testutil.FailErr(t, "open upgraded store", err)
				for _, table := range []string{"pending_compaction_enrichments", "pending_compaction_spill_refs"} {
					var name string
					err := reader.QueryRowContext(ctx, `SELECT name FROM sqlite_master WHERE type = 'table' AND name = ?`, table).Scan(&name)
					testutil.FailErr(t, "check table "+table, err)
					if name != table {
						t.Fatalf("table %s missing after upgrade from %s", table, version)
					}
				}
				assertNoForeignKeyViolations(t, reader, version)
				testutil.FailErr(t, "close reader", reader.Close())
			}

			// Verify constraints and round-trip writes on the upgraded store.
			writer, err := Open(path)
			testutil.FailErr(t, "open upgraded writer", err)
			defer func() { _ = writer.Close() }()
			q := New(writer)
			var sessionID, projectID string
			testutil.FailErr(t, "pick existing session", writer.QueryRowContext(ctx, `SELECT id, project_id FROM sessions LIMIT 1`).Scan(&sessionID, &projectID))
			testutil.FailErr(t, "upsert pending enrichment", q.UpsertPendingCompactionEnrichment(ctx, UpsertPendingCompactionEnrichmentParams{
				SessionID:               sessionID,
				SourceGeneration:        0,
				EpisodeID:               "ep:0:0::0",
				ChunkRevision:           1,
				CoveredThroughOrd:       0,
				CoveredThroughMessageID: sql.NullString{},
				SourceSeq:               0,
				ViewJson:                `{"format":1,"messages":[]}`,
				TokensBefore:            100,
				TokensAfter:             50,
				CreatedAt:               "2026-01-01T00:00:00Z",
			}))
			testutil.FailErr(t, "insert pending spill ref", q.InsertPendingCompactionSpillRef(ctx, InsertPendingCompactionSpillRefParams{
				SessionID: sessionID,
				ProjectID: projectID,
				RelPath:   "tool-output/example.txt",
			}))
			count, err := q.CountMessageSpillRefsByPath(ctx, CountMessageSpillRefsByPathParams{
				TargetProjectID: projectID,
				TargetRelPath:   "tool-output/example.txt",
			})
			testutil.FailErr(t, "count spill refs including pending stage", err)
			if count != 1 {
				t.Fatalf("pending spill ref count = %d, want 1", count)
			}
			// Reject empty episode_id via CHECK constraint.
			if err := q.UpsertPendingCompactionEnrichment(ctx, UpsertPendingCompactionEnrichmentParams{
				SessionID:        sessionID,
				SourceGeneration: 0,
				EpisodeID:        "",
				ChunkRevision:    2,
				ViewJson:         `{"format":1,"messages":[]}`,
				CreatedAt:        "2026-01-01T00:00:00Z",
			}); err == nil {
				t.Fatal("expected CHECK constraint failure for empty episode_id")
			}
		})
	}
}
