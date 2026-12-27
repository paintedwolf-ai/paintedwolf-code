package db

import (
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
)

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
		members := slices.DeleteFunc(all, func(row ListSessionWorkAreasRow) bool { return row.RootSessionID != "chat" })
		if len(all) != 5 || !slices.EqualFunc(members, chat, func(a ListSessionWorkAreasRow, b ListChatWorkAreasRow) bool {
			return ListChatWorkAreasRow(a) == b
		}) {
			t.Fatalf("initial membership %+v disagrees with recheck %+v", members, chat)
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
