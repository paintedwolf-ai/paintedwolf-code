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
		Project: projectA,
		Viewer:  testutil.HostOwner(),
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

	outbox.Start(ctx)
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

	// 3. Legitimate non-UUID historical session IDs (including colons/slashes)
	// matching FormatFindingID(session, seq) and entity_revision also translate cleanly.
	const colonSession = "ns:root/session"
	testdbseed.InsertSession(t, sqlDB, colonSession, projectA)
	colonFindingKey := findings.FormatFindingID(colonSession, 7)
	colonStoredID := events.SharedFindingsEventIDPrefix + colonFindingKey
	_, err = sqlDB.ExecContext(ctx,
		`INSERT INTO event_outbox(event_id, topic, project_id, session_id, facet, entity_revision, data_json, created_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		colonStoredID, string(api.EventTopicFindings), projectA, colonSession, "shared_findings", 7, `{"revision":7}`, time.Now().UTC().Format(time.RFC3339Nano),
	)
	testutil.FailErr(t, "seed colon-session legacy row", err)
	outbox.Notify()
	testutil.FailErr(t, "wait colon-session legacy row", outbox.Wait(ctx))
	select {
	case env := <-ch:
		wantColonUUID := events.SharedFindingsEventID(colonFindingKey)
		if env.EventID != wantColonUUID || env.Scope.SessionID != colonSession {
			t.Fatalf("colon-session legacy row = (%q, %q), want (%q, %q)", env.EventID, env.Scope.SessionID, wantColonUUID, colonSession)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for colon-session legacy envelope")
	}

	// 4. General publisher and enqueue paths MUST reject even well-formed historical
	// shared_findings: IDs so compatibility translation never widens general acceptance.
	legacyKey := events.PublishKey{
		Project:        projectA,
		Session:        sessionA,
		Facet:          "shared_findings",
		EventID:        legacyStoredID,
		EntityRevision: 1,
	}
	if err := outbox.Enqueue(ctx, api.EventTopicFindings, legacyKey, api.FindingsEvent{Revision: 1}); err == nil {
		t.Fatal("expected Enqueue with historical non-UUID shared_findings EventID to fail")
	}
	if err := hub.Publish(ctx, api.EventTopicFindings, legacyKey, api.FindingsEvent{Revision: 1}); err == nil {
		t.Fatal("expected MemoryHub.Publish with historical non-UUID shared_findings EventID to fail")
	}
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

	// 5. Real outbox-boundary rejection: malformed suffixes, session mismatches,
	// revision mismatches, and wrong topic/facet rows seeded directly into event_outbox
	// must be discarded by Outbox.drain without publishing any envelope.
	malformedRows := []struct {
		name     string
		topic    api.EventTopic
		session  string
		facet    string
		eventID  string
		revision uint64
	}{
		{name: "empty_suffix", topic: api.EventTopicFindings, session: sessionA, facet: "shared_findings", eventID: "shared_findings:", revision: 1},
		{name: "missing_seq", topic: api.EventTopicFindings, session: sessionA, facet: "shared_findings", eventID: "shared_findings:" + sessionA, revision: 1},
		{name: "non_numeric_seq", topic: api.EventTopicFindings, session: sessionA, facet: "shared_findings", eventID: "shared_findings:" + sessionA + ":abc", revision: 1},
		{name: "zero_seq", topic: api.EventTopicFindings, session: sessionA, facet: "shared_findings", eventID: "shared_findings:" + sessionA + ":0", revision: 0},
		{name: "negative_seq", topic: api.EventTopicFindings, session: sessionA, facet: "shared_findings", eventID: "shared_findings:" + sessionA + ":-1", revision: 1},
		{name: "leading_zero_seq", topic: api.EventTopicFindings, session: sessionA, facet: "shared_findings", eventID: "shared_findings:" + sessionA + ":01", revision: 1},
		{name: "plus_sign_seq", topic: api.EventTopicFindings, session: sessionA, facet: "shared_findings", eventID: "shared_findings:" + sessionA + ":+1", revision: 1},
		{name: "trailing_colon_garbage", topic: api.EventTopicFindings, session: sessionA, facet: "shared_findings", eventID: "shared_findings:" + sessionA + ":1:extra", revision: 1},
		{name: "session_mismatch", topic: api.EventTopicFindings, session: sessionA, facet: "shared_findings", eventID: "shared_findings:" + sessionB + ":1", revision: 1},
		{name: "revision_mismatch", topic: api.EventTopicFindings, session: sessionA, facet: "shared_findings", eventID: "shared_findings:" + sessionA + ":2", revision: 1},
		{name: "wrong_topic", topic: api.EventTopicProject, session: sessionA, facet: "shared_findings", eventID: legacyStoredID, revision: 1},
		{name: "wrong_facet", topic: api.EventTopicFindings, session: sessionA, facet: "other_facet", eventID: legacyStoredID, revision: 1},
	}
	for _, tc := range malformedRows {
		if _, ok := events.CanonicalWireEventID(tc.topic, events.PublishKey{
			Project:        projectA,
			Session:        tc.session,
			Facet:          tc.facet,
			EventID:        tc.eventID,
			EntityRevision: tc.revision,
		}); ok {
			t.Fatalf("CanonicalWireEventID unexpectedly accepted %s (%q)", tc.name, tc.eventID)
		}
		_, err = sqlDB.ExecContext(ctx,
			`INSERT INTO event_outbox(event_id, topic, project_id, session_id, facet, entity_revision, data_json, created_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
			tc.eventID, string(tc.topic), projectA, tc.session, tc.facet, tc.revision, `{"revision":1}`, time.Now().UTC().Format(time.RFC3339Nano),
		)
		testutil.FailErr(t, "seed malformed outbox row "+tc.name, err)
	}
	sentinelID := uuid.NewString()
	testutil.FailErr(t, "enqueue sentinel after malformed rows", outbox.Enqueue(ctx, api.EventTopicFindings, events.PublishKey{
		Project:        projectA,
		Session:        sessionB,
		Facet:          "shared_findings",
		EventID:        sentinelID,
		EntityRevision: 99,
	}, api.FindingsEvent{Revision: 99}))
	outbox.Notify()
	testutil.FailErr(t, "wait malformed drain + sentinel", outbox.Wait(ctx))
	select {
	case env := <-ch:
		if env.EventID != sentinelID {
			t.Fatalf("expected all malformed outbox rows to be discarded before sentinel %q, got unexpected envelope %q", sentinelID, env.EventID)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for sentinel envelope after malformed outbox rows")
	}
	var remaining int
	testutil.FailErr(t, "count remaining outbox rows", sqlDB.QueryRowContext(ctx, `SELECT COUNT(*) FROM event_outbox`).Scan(&remaining))
	if remaining != 0 {
		t.Fatalf("expected all malformed and sentinel outbox rows drained/discarded, %d remain", remaining)
	}
}
