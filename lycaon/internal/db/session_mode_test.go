package db

import (
	"database/sql"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestRevision5BackfillsSessionModeFromRetainedAdmission(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "store.db")
	source := releasedRevision4Store(t, path)
	_, err := source.ExecContext(ctx, `
		INSERT INTO sessions(id, project_id, owner_person_id, posture, parent_session_id, created_at, activity_at, updated_at)
		SELECT 'old-worker', project_id, owner_person_id, posture, id, created_at, activity_at, updated_at
		FROM sessions WHERE id = 'fixture-session';
		INSERT INTO sessions(id, project_id, owner_person_id, posture, created_at, activity_at, updated_at)
		SELECT 'empty-chat', project_id, owner_person_id, posture, created_at, activity_at, updated_at
		FROM sessions WHERE id = 'fixture-session';
		INSERT INTO prompt_submissions(id, session_id, admission_seq, project_id, input_digest, input_json, status, origin, created_at)
		SELECT 'prior-prompt', id, 1, project_id, 'fixture', '{}', 'complete', 'loop_wake', created_at
		FROM sessions WHERE id = 'old-worker';
		INSERT INTO workflow_runs (id, session_id, project_id, workflow_id, workflow_version, status, attach_policy, current_phase, created_at, updated_at)
		SELECT 'dormant-run', id, project_id, 'fixture', '1', 'running', 'session_create', 'initial', created_at, updated_at
		FROM sessions WHERE id = 'empty-chat';`)
	testutil.FailErr(t, "seed released chat activity", err)
	testutil.FailErr(t, "close released store", source.Close())
	testutil.FailErr(t, "upgrade store", UpgradeStaged(ctx, path))

	upgraded, err := sql.Open("sqlite", path)
	testutil.FailErr(t, "open upgraded store", err)
	defer upgraded.Close()
	var applied int
	err = upgraded.QueryRowContext(ctx, `SELECT COUNT(*) FROM schema_migrations
		WHERE id = 'source-manifests-and-command-records' AND from_revision = 4 AND to_revision = 5`).Scan(&applied)
	testutil.FailErr(t, "read session mode migration ledger", err)
	if applied != 1 {
		t.Fatalf("session mode migration applied %d times", applied)
	}

	for _, want := range []struct {
		id, root, mode string
		started        int
	}{
		{id: "fixture-session", root: "fixture-session", mode: "agent", started: 1},
		{id: "old-worker", root: "fixture-session"},
		{id: "empty-chat", root: "empty-chat", mode: "agent"},
	} {
		var root, mode string
		var started int
		err := upgraded.QueryRowContext(ctx, "SELECT root_session_id, COALESCE(mode, ''), started FROM sessions WHERE id = ?", want.id).
			Scan(&root, &mode, &started)
		testutil.FailErr(t, "read backfilled session mode", err)
		if root != want.root || mode != want.mode || started != want.started {
			t.Fatalf("%s: got root=%q mode=%q started=%d, want %+v", want.id, root, mode, started, want)
		}
	}
	for _, update := range []string{
		"UPDATE sessions SET started = 0 WHERE id = 'fixture-session'",
		"UPDATE sessions SET mode = 'ask' WHERE id = 'fixture-session'",
	} {
		if _, err := upgraded.ExecContext(ctx, update); err == nil {
			t.Fatalf("SQLite accepted an invalid mode transition: %s", update)
		}
	}
	if _, err := upgraded.ExecContext(ctx, "UPDATE sessions SET mode = 'ask' WHERE id = 'empty-chat'"); err != nil {
		t.Fatalf("SQLite rejected an allowed mode change on an unstarted chat: %v", err)
	}
	var updatedMode string
	testutil.FailErr(t, "read updated mode", upgraded.QueryRowContext(ctx, "SELECT mode FROM sessions WHERE id = 'empty-chat'").Scan(&updatedMode))
	if updatedMode != "ask" {
		t.Fatalf("empty-chat mode after allowed change = %q, want ask", updatedMode)
	}
}

func TestChatWorkAreasUseIndexedMembership(t *testing.T) {
	ctx := t.Context()
	store, err := Open(filepath.Join(t.TempDir(), "store.db"))
	testutil.FailErr(t, "open store", err)
	t.Cleanup(func() { _ = store.Close() })
	testdbseed.InsertSession(t, store, "chat", "project")
	testdbseed.InsertChildSession(t, store, "worker", "chat")
	testdbseed.InsertChildSession(t, store, "assistant", "worker")
	testdbseed.InsertSession(t, store, "other", "second")
	testdbseed.InsertChildSession(t, store, "peer", "other")
	_, err = store.ExecContext(ctx, "UPDATE sessions SET scratch_name = 'abcdefghij' WHERE id = 'worker'")
	testutil.FailErr(t, "assign worker folder", err)
	q := New(store)
	check := func(childMode string) {
		t.Helper()
		all, err := q.ListSessionWorkAreas(ctx)
		testutil.FailErr(t, "list work areas", err)
		chat, err := q.ListChatWorkAreas(ctx, "chat")
		testutil.FailErr(t, "recheck chat membership", err)
		want := []ListChatWorkAreasRow{
			{ID: "assistant", RootSessionID: "chat", EffectiveMode: childMode},
			{ID: "chat", RootSessionID: "chat", EffectiveMode: "agent"},
			{ID: "worker", RootSessionID: "chat", ScratchName: "abcdefghij", EffectiveMode: childMode},
		}
		if !slices.Equal(chat, want) {
			t.Fatalf("chat members = %+v, want %+v", chat, want)
		}
		var members, otherMembers []ListChatWorkAreasRow
		for _, row := range all {
			item := ListChatWorkAreasRow(row)
			if row.RootSessionID == "chat" {
				members = append(members, item)
			} else {
				otherMembers = append(otherMembers, item)
			}
		}
		wantOther := []ListChatWorkAreasRow{
			{ID: "other", RootSessionID: "other", EffectiveMode: "agent"},
			{ID: "peer", RootSessionID: "other", EffectiveMode: "agent"},
		}
		if !slices.Equal(members, chat) {
			t.Fatalf("initial membership %+v disagrees with recheck %+v", members, chat)
		}
		if !slices.Equal(otherMembers, wantOther) {
			t.Fatalf("other chat members = %+v, want %+v", otherMembers, wantOther)
		}
	}
	check("agent")
	// A child with unverifiable authority must still prevent reclamation.
	_, err = store.ExecContext(ctx, "UPDATE sessions SET project_id = 'second' WHERE id = 'chat'")
	testutil.FailErr(t, "separate chat and worker projects", err)
	check("")

	rows, err := store.QueryContext(ctx, "EXPLAIN QUERY PLAN "+listChatWorkAreas, "chat")
	testutil.FailErr(t, "explain membership check", err)
	defer func() { _ = rows.Close() }()
	indexed := false
	for rows.Next() {
		var id, parent, unused int
		var detail string
		testutil.FailErr(t, "read membership plan", rows.Scan(&id, &parent, &unused, &detail))
		if strings.HasPrefix(detail, "SCAN ") {
			t.Fatalf("membership check scans unrelated sessions: %s", detail)
		}
		indexed = indexed || strings.Contains(detail, "idx_sessions_root_session")
	}
	testutil.FailErr(t, "finish membership plan", rows.Err())
	if !indexed {
		t.Fatal("membership check has no root session lookup")
	}
}
