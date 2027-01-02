package eventoutbox

import (
	"testing"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestLegacyNonUUIDWaitingRowMigratesOnceAndPreservesUUIDAcrossRestart(t *testing.T) {
	ctx := t.Context()
	sqlDB := testDB(t)

	projectID := uuid.NewString()

	// 1. Seed a waiting legacy row with old shared_findings:<chat>:<number> event_id.
	_, err := sqlDB.ExecContext(ctx, `
		INSERT INTO event_outbox(topic, project_id, session_id, facet, event_id, entity_revision, data_json, created_at)
		VALUES (?, ?, ?, 'shared_findings', ?, 1, '{"ok":true}', '2026-12-29T00:00:00Z')`,
		string(api.EventTopicFindings), projectID, "sess-1", "shared_findings:sess-1:1")
	testutil.FailErr(t, "insert legacy row", err)

	// First drain fails during Publish after persisting the migrated UUID.
	hub1 := &recordingHub{failures: 1}
	outbox1 := New(sqlDB, hub1)
	if err := outbox1.drain(ctx); err == nil {
		t.Fatal("expected first drain to fail on hub error")
	}
	if len(hub1.published) != 1 {
		t.Fatalf("first drain published %d events, want 1", len(hub1.published))
	}
	migratedID := hub1.published[0]
	if _, parseErr := uuid.Parse(migratedID); parseErr != nil {
		t.Fatalf("migrated event_id %q is not a valid UUID: %v", migratedID, parseErr)
	}
	if outboxRows(t, sqlDB) != 1 {
		t.Fatalf("row must remain in event_outbox after failed publish")
	}

	// Simulate restart with a fresh Outbox on the same DB: must deliver the EXACT same migrated UUID.
	hub2 := &recordingHub{}
	outbox2 := New(sqlDB, hub2)
	testutil.FailErr(t, "second drain after restart", outbox2.drain(ctx))
	if len(hub2.published) != 1 || hub2.published[0] != migratedID {
		t.Fatalf("restart published %v, want single [%s]", hub2.published, migratedID)
	}
	if outboxRows(t, sqlDB) != 0 {
		t.Fatalf("outbox rows after delivery = %d, want 0", outboxRows(t, sqlDB))
	}

	// 2. A valid UUID event_id stays unchanged.
	validID := uuid.NewString()
	_, err = sqlDB.ExecContext(ctx, `
		INSERT INTO event_outbox(topic, project_id, session_id, facet, event_id, entity_revision, data_json, created_at)
		VALUES (?, ?, ?, 'shared_findings', ?, 1, '{"ok":true}', '2026-12-29T00:00:01Z')`,
		string(api.EventTopicFindings), projectID, "sess-1", validID)
	testutil.FailErr(t, "insert valid uuid row", err)

	// 3. A malformed scope (missing required project_id/session_id) is refused and dropped, never published.
	_, err = sqlDB.ExecContext(ctx, `
		INSERT INTO event_outbox(topic, project_id, session_id, facet, event_id, entity_revision, data_json, created_at)
		VALUES (?, '', '', '', ?, 1, '{"ok":true}', '2026-12-29T00:00:02Z')`,
		string(api.EventTopicFindings), "shared_findings:missing-scope:2")
	testutil.FailErr(t, "insert malformed scope row", err)

	hub3 := &recordingHub{}
	outbox3 := New(sqlDB, hub3)
	testutil.FailErr(t, "third drain", outbox3.drain(ctx))
	if len(hub3.published) != 1 || hub3.published[0] != validID {
		t.Fatalf("third drain published %v, want only valid [%s]", hub3.published, validID)
	}
	if outboxRows(t, sqlDB) != 0 {
		t.Fatalf("outbox rows after third drain = %d, want 0", outboxRows(t, sqlDB))
	}
}
