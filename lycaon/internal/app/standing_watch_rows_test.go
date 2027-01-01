package app

import (
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/watch"
)

// A proposal is the person's to decide. Until then it observes nothing, and what
// the person decided is what the chat reads back.
func TestAWatchIsProposedAsARowAndKeptByThePerson(t *testing.T) {
	a := newWatchApp(t)
	ctx := t.Context()
	store := a.Sessions.Manager.Coordinator.Runtime.CoordinatorLoop().Waits.Subscriptions.WatchStore()
	insert := func(name, conditions string) string {
		return `sqlite3 "$db/records.db" <<'SQL'
INSERT INTO standing_watches(name, prompt, conditions) VALUES ('` + name + `', 'Read what''s new', ` + conditions + `);
SQL`
	}
	states := func() string {
		return a.run(t, `sqlite3 "$db/records.db" "SELECT name, state, conditions FROM standing_watches ORDER BY created_at, name"`)
	}
	handle := func(name string) (handle string) {
		t.Helper()
		testutil.FailErr(t, "find "+name, a.DB.QueryRowContext(ctx, `SELECT handle FROM watch_registrations WHERE session_id = ? AND json_extract(standing_draft, '$.name') = ? ORDER BY seq DESC`, a.session.ID, name).Scan(&handle))
		return handle
	}

	const branch = `json_array(json_object('kind', 'git_ref', 'root', 'watched', 'ref', 'refs/heads/main'))`
	a.run(t, insert("branch", branch))
	a.run(t, insert("hourly", `json_array(json_object('kind', 'timer', 'every_minutes', 60))`))
	if got := states(); got != "branch|proposed|[{\"kind\":\"git_ref\",\"root\":\"watched\",\"ref\":\"refs/heads/main\"}]\nhourly|proposed|[{\"kind\":\"timer\",\"every_minutes\":60}]" {
		t.Fatalf("after the proposals: %s", got)
	}

	declined := handle("branch")
	_, err := store.Standing().CancelByPerson(ctx, a.session.ID, declined)
	testutil.FailErr(t, "decline", err)
	if status, _, raw := a.execute(t, insert("branch again", branch)); status == 0 || !strings.Contains(raw, policycode.WatchDraftDismissed.String()) {
		t.Fatalf("a declined watch was proposed again: %s", raw)
	}

	person := testdbseed.OwnerID(t, a.DB)
	proposal := handle("hourly")
	kept, _, err := store.Standing().KeepAgentWatch(ctx, person, a.session.ID, proposal, watch.StandingWatchInput{}, 0)
	testutil.FailErr(t, "keep", err)
	got := states()
	for _, want := range []string{"branch|dismissed|", "hourly|kept|", "hourly|enabled|"} {
		if !strings.Contains(got, want) {
			t.Fatalf("rows lack %q: %s", want, got)
		}
	}

	if _, _, raw := a.execute(t, insert("hourly too", `json_array(json_object('kind', 'timer', 'every_minutes', 60))`)); !strings.Contains(raw, kept.WatchID) {
		t.Errorf("the proposal does not name the watch that it overlaps: %s", raw)
	}

	for name, refused := range map[string]string{
		"own worker":  `json_array(json_object('kind', 'all_workers_idle'))`,
		"no folder":   `json_array(json_object('kind', 'git_ref', 'root', 'elsewhere', 'ref', 'refs/heads/main'))`,
		"too often":   `json_array(json_object('kind', 'timer', 'every_minutes', 1))`,
		"no list":     `'every hour'`,
		"no triggers": `json_array()`,
	} {
		if status, _, raw := a.execute(t, insert(name, refused)); status == 0 || !strings.Contains(raw, policycode.WatchDraftInvalid.String()) {
			t.Errorf("%s: %s", name, raw)
		}
	}
}

// A proposal whose time comes before the person decides stays open.
func TestAProposalObservesNothing(t *testing.T) {
	a := newWatchApp(t)
	a.run(t, `sqlite3 "$db/records.db" <<'SQL'
INSERT INTO standing_watches(name, prompt, conditions) VALUES ('soon', 'Look', json_array(json_object('kind', 'timer', 'delay_ms', 1000)));
SQL`)
	a.run(t, `sleep 2`)
	if got := a.run(t, `sqlite3 "$db/records.db" "SELECT state FROM standing_watches"`); got != "proposed" {
		t.Fatalf("state after its time: %s", got)
	}
}
