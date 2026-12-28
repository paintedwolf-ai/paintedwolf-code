package eventoutbox_test

import (
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/eventoutbox"
	"github.com/lycaon/lycaon/internal/events"
	"github.com/lycaon/lycaon/internal/findings"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestFindingsEventIDCanonicalUUIDAndLegacyOutboxCompatibility(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	sqlDB := testdbfixture.Open(t, "store.db")
	hub := events.NewMemoryHub()
	outbox := eventoutbox.New(sqlDB, hub)

	const (
		sessionA = "018eca20-5608-7a55-824f-920998f472c1"
		sessionB = "018eca20-5608-7a55-824f-920998f472c2"
	)
	projectA := testdbseed.DefaultProjectID
	testdbseed.InsertSession(t, sqlDB, sessionA, projectA)
	testdbseed.InsertSession(t, sqlDB, sessionB, projectA)

	ch, cancel, err := hub.Subscribe(ctx, events.Subscription{
		Topics:  []api.EventTopic{api.EventTopicFindings},
		Project: projectA,
	})
	testutil.FailErr(t, "subscribe findings", err)
	defer cancel()

	// 1. Seed a legacy pending event_outbox row (historical "shared_findings:<session>:<seq>")
	// alongside a new finding appended via findings.SQLStore (mixed old pending + new row).
	legacyFindingKey := findings.FormatFindingID(sessionA, 1)
	legacyStoredID := events.SharedFindingsEventIDPrefix + legacyFindingKey
	_, err = sqlDB.ExecContext(ctx,
		`INSERT INTO event_outbox(event_id, topic, project_id, session_id, facet, entity_revision, data_json, created_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		legacyStoredID, string(api.EventTopicFindings), projectA, sessionA, "shared_findings", 1, `{"revision":1}`, time.Now().UTC().Format(time.RFC3339Nano),
	)
	testutil.FailErr(t, "seed legacy outbox row", err)

	store := findings.NewSQLStore(sqlDB)
	store.SetEventOutbox(outbox)
	inserted, err := store.Append(ctx, sessionB, "worker-1", "new finding", "", "body")
	testutil.FailErr(t, "append new finding", err)
	if !inserted {
		t.Fatal("expected new finding to be inserted")
	}

	testutil.FailErr(t, "start outbox", outbox.Start(ctx))
	defer func() { _ = outbox.Close() }()
	testutil.FailErr(t, "wait mixed outbox", outbox.Wait(ctx))

	received := map[string]api.EventEnvelope{}
	deadline := time.After(2 * time.Second)
	for len(received) < 2 {
		select {
		case env := <-ch:
			received[env.Scope.SessionID] = env
		case <-deadline:
			t.Fatalf("timed out waiting for 2 findings envelopes, got %d", len(received))
		}
	}

	wantLegacyUUID := events.SharedFindingsEventID(legacyFindingKey)
	wantNewUUID := events.SharedFindingsEventID(findings.FormatFindingID(sessionB, 1))
	for sess, env := range received {
		parsed, parseErr := uuid.Parse(env.EventID)
		if parseErr != nil {
			t.Fatalf("session %s envelope has non-UUID event_id %q: %v", sess, env.EventID, parseErr)
		}
		if env.EventID != parsed.String() {
			t.Fatalf("session %s envelope event_id %q is not canonical UUID %q", sess, env.EventID, parsed.String())
		}
	}
	if got := received[sessionA].EventID; got != wantLegacyUUID {
		t.Fatalf("legacy row wire event_id = %q, want deterministic UUIDv5 %q", got, wantLegacyUUID)
	}
	if got := received[sessionB].EventID; got != wantNewUUID {
		t.Fatalf("new row wire event_id = %q, want deterministic UUIDv5 %q", got, wantNewUUID)
	}
	if wantLegacyUUID == wantNewUUID {
		t.Fatalf("distinct sessions collided on wire event_id %q", wantLegacyUUID)
	}

	// 2. Redelivery / replay of the same legacy row produces the exact same canonical UUID.
	_, err = sqlDB.ExecContext(ctx,
		`INSERT INTO event_outbox(event_id, topic, project_id, session_id, facet, entity_revision, data_json, created_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		legacyStoredID, string(api.EventTopicFindings), projectA, sessionA, "shared_findings", 1, `{"revision":1}`, time.Now().UTC().Format(time.RFC3339Nano),
	)
	testutil.FailErr(t, "re-seed legacy row for redelivery", err)
	outbox.Notify()
	testutil.FailErr(t, "wait redelivery", outbox.Wait(ctx))
	select {
	case env := <-ch:
		if env.EventID != wantLegacyUUID {
			t.Fatalf("redelivered legacy row event_id = %q, want stable %q", env.EventID, wantLegacyUUID)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for redelivered legacy envelope")
	}

	// 3. Targeted compatibility MUST NOT silently translate arbitrary non-UUID IDs
	// on other topics or facets, and Enqueue/Publish must reject non-UUID caller IDs.
	if err := outbox.Enqueue(ctx, api.EventTopicProject, events.PublishKey{
		Project: projectA,
		EventID: "not-a-uuid",
	}, map[string]string{}); err == nil {
		t.Fatal("expected Enqueue with non-UUID EventID to fail")
	}
	if err := hub.Publish(ctx, api.EventTopicProject, events.PublishKey{
		Project: projectA,
		EventID: "not-a-uuid",
	}, map[string]string{}); err == nil {
		t.Fatal("expected MemoryHub.Publish with non-UUID EventID to fail")
	}
	if _, ok := events.CanonicalWireEventID(api.EventTopicProject, events.PublishKey{
		Project: projectA,
		Session: sessionA,
		Facet:   "shared_findings",
		EventID: legacyStoredID,
	}); ok {
		t.Fatal("CanonicalWireEventID must not translate shared_findings: prefix on non-findings topic")
	}
	if _, ok := events.CanonicalWireEventID(api.EventTopicFindings, events.PublishKey{
		Project: projectA,
		Session: sessionA,
		Facet:   "other_facet",
		EventID: legacyStoredID,
	}); ok {
		t.Fatal("CanonicalWireEventID must not translate shared_findings: prefix on unrelated facet")
	}
}
