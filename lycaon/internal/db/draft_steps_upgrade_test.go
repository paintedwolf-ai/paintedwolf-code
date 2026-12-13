package db

import (
	"database/sql"
	"fmt"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

type releasedDraft struct {
	id         string
	wantStatus api.DraftStatus
	searchHits int
}

func TestDraftUpgradePreservesIndexedRowsAndClassifiesToolSteps(t *testing.T) {
	path := filepath.Join(t.TempDir(), "drafts.db")
	source := releasedRevision4Store(t, path)
	tx, err := source.BeginTx(t.Context(), nil)
	testutil.FailErr(t, "begin released draft fixture", err)
	var drafts []releasedDraft
	for _, role := range api.AllMessageRoleValues() {
		for _, kind := range []api.MessageKind{"", api.MessageKindDraft} {
			for _, status := range append(api.AllDraftStatusValues(), "") {
				if status == api.DraftStatusStep {
					continue // This status is the migration's destination.
				}
				for _, visibility := range api.AllMessageVisibilityValues() {
					for _, calls := range []string{"", "[]", `[{"id":"call","name":"read","args":{}}]`} {
						row := api.Message{Role: role, Kind: kind, DraftStatus: status, Visibility: visibility}
						drafts = append(drafts, seedReleasedDraft(t, tx, len(drafts)+1, row, calls))
					}
				}
			}
		}
	}
	testutil.FailErr(t, "commit released draft fixture", tx.Commit())
	testutil.FailErr(t, "close released draft store", source.Close())
	testutil.FailErr(t, "upgrade drafts", UpgradeStaged(t.Context(), path))
	store, err := sql.Open("sqlite", path)
	testutil.FailErr(t, "open upgraded drafts", err)
	defer func() { testutil.FailErr(t, "close upgraded drafts", store.Close()) }()
	for _, row := range drafts {
		var status api.DraftStatus
		testutil.FailErr(t, "read migrated draft status", store.QueryRowContext(t.Context(),
			"SELECT draft_status FROM messages WHERE id=?", row.id).Scan(&status))
		if status != row.wantStatus || draftSearchHits(t, store, row.id) != row.searchHits {
			t.Fatalf("%s: status=%q, want %q with %d search hits", row.id, status, row.wantStatus, row.searchHits)
		}
	}
}

func seedReleasedDraft(t *testing.T, tx *sql.Tx, ord int, row api.Message, calls string) releasedDraft {
	t.Helper()
	id := fmt.Sprintf("draftprobe%d", ord)
	_, err := tx.ExecContext(t.Context(), `
		INSERT INTO session_entries(id, session_id, ord, resource_kind, resource_id, created_at)
		VALUES (?, 'fixture-session', ?, 'utterance', ?, '2026-01-01T00:00:00Z')`, id, ord, id)
	testutil.FailErr(t, "insert released slot", err)
	_, err = tx.ExecContext(t.Context(), `
		INSERT INTO messages(id, entry_id, session_id, role, content, origin, authority, trust_tier, kind, draft_status, tool_calls_json, visibility, ts)
		VALUES (?, ?, 'fixture-session', ?, ?, 'model', 'none', 'trusted', ?, ?, ?, ?, '2026-01-01T00:00:00Z')`,
		id, id, row.Role, id, row.Kind, row.DraftStatus, calls, row.Visibility)
	testutil.FailErr(t, "insert released draft", err)
	want := row.DraftStatus
	if row.Role == api.MessageRoleAssistant && want == api.DraftStatusCommitted && calls != "" && calls != "[]" {
		want = api.DraftStatusStep
	}
	return releasedDraft{id: id, wantStatus: want, searchHits: draftSearchHits(t, tx, id)}
}

func draftSearchHits(t *testing.T, store DBTX, term string) int {
	t.Helper()
	var count int
	testutil.FailErr(t, "search draft", store.QueryRowContext(t.Context(),
		"SELECT count(*) FROM messages_fts WHERE messages_fts MATCH ?", term).Scan(&count))
	return count
}
