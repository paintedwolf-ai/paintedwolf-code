package call_test

import (
	"context"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/agentpresence"
	"github.com/lycaon/lycaon/internal/call"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
)

type reservationPresence struct {
	tools.PresenceReporter
	reserved, released []agentpresence.Target
	allReleased        bool
}

func (p *reservationPresence) Reserved(targets []agentpresence.Target) { p.reserved = targets }
func (p *reservationPresence) Released(targets []agentpresence.Target) {
	p.released, p.allReleased = targets, targets == nil
}

func TestHandoffToolsPreserveSessionAgentAndReservationEffects(t *testing.T) {
	database := openCallTestDB(t)
	lookup := call.StoreSessionLookup{Get: func(context.Context, string) (string, error) { return "/tmp/a", nil }}
	manager := call.NewSQLManager(database, lookup)
	registry := tools.NewDefaultRegistry()
	testutil.FailErr(t, "register handoff tools", call.RegisterHandoffTools(registry, call.HandoffToolDeps{Calls: manager}))
	presence := &reservationPresence{}
	invocation := tools.ToolContext{
		Identity: tools.InvocationIdentity{SessionID: "child", ParentSessionID: "sess-b", HandoffSessionID: "sess-a", Agent: "child-agent", HandoffAgentID: "parent-agent"},
		Source:   tools.InvocationSource{ActiveRootID: "root"},
		Effects:  tools.InvocationEffects{Presence: presence},
	}
	run := func(name string, args map[string]any) {
		t.Helper()
		_, err := registry.Run(t.Context(), name, args, invocation)
		testutil.FailErr(t, "run "+name, err)
	}
	run("handoff_reserve", map[string]any{"paths": []string{" src/main.go "}})
	rows, err := manager.ListActiveReservations(t.Context(), "sess-a")
	testutil.FailErr(t, "read handoff reservation", err)
	if len(rows) != 1 || rows[0].Path != " src/main.go " || rows[0].Agent != "parent-agent" {
		t.Fatalf("handoff reservation = %+v", rows)
	}
	if len(presence.reserved) != 1 || presence.reserved[0] != (agentpresence.Target{RootID: "root", Path: " src/main.go "}) {
		t.Fatalf("reservation presence = %+v", presence.reserved)
	}
	run("handoff_release", map[string]any{"paths": []any{" src/main.go ", " "}})
	rows, err = manager.ListActiveReservations(t.Context(), "sess-a")
	testutil.FailErr(t, "read released reservation", err)
	if len(rows) != 0 || len(presence.released) != 2 || presence.released[1].Path != " " || presence.released[0].Path != " src/main.go " {
		t.Fatalf("release did not settle reservation: rows=%+v presence=%+v", rows, presence.released)
	}
	run("handoff_reserve", map[string]any{"session_id": "sess-b", "agent": "explicit-agent", "paths": []any{"other.go"}})
	rows, err = manager.ListActiveReservations(t.Context(), "sess-b")
	testutil.FailErr(t, "read explicit reservation", err)
	if len(rows) != 1 || rows[0].Agent != "explicit-agent" {
		t.Fatalf("explicit reservation = %+v", rows)
	}
	run("handoff_release_all", map[string]any{"session_id": "sess-b", "agent": "explicit-agent"})
	if !presence.allReleased {
		t.Fatal("release all omitted presence notification")
	}
	rows, err = manager.ListActiveReservations(t.Context(), "sess-b")
	testutil.FailErr(t, "read released session reservations", err)
	if len(rows) != 0 {
		t.Fatalf("release all left reservations: %+v", rows)
	}
	for _, paths := range []any{[]string{}, []string{""}, []any{" ", 3}, "other.go"} {
		_, err := registry.Run(t.Context(), "handoff_reserve", map[string]any{"paths": paths}, invocation)
		if reject := toolrejection.AsToolReject(err); reject == nil || reject.Code != policycode.ToolArgsInvalid {
			t.Fatalf("invalid paths %+v returned %v", paths, err)
		}
	}
}

func TestReservationSpellingsAreIndependent(t *testing.T) {
	ctx := t.Context()
	db := openCallTestDB(t)
	lookup := call.StoreSessionLookup{Get: func(context.Context, string) (string, error) { return "/tmp/a", nil }}
	manager := call.NewSQLManager(db, lookup)
	paths := []string{" ", " z", "z", "z "}
	out, err := manager.Reserve(ctx, "sess-a", paths, "job-a")
	testutil.FailErr(t, "reserve spellings", err)
	if !slices.Equal(out.Reserved, paths) {
		t.Fatalf("reserved %q", out.Reserved)
	}
	rows, err := manager.ListActiveReservations(ctx, "sess-a")
	testutil.FailErr(t, "read spellings", err)
	var active []string
	for _, row := range rows {
		active = append(active, row.Path)
	}
	if !slices.Equal(active, paths) {
		t.Fatalf("active %q", active)
	}
	out, err = manager.Reserve(ctx, "sess-b", paths, "job-b")
	testutil.FailErr(t, "check overlapping spellings", err)
	if !slices.Equal(out.Blocked, paths) {
		t.Fatalf("blocked %q", out.Blocked)
	}
	for _, path := range paths {
		testutil.FailErr(t, "release one spelling", manager.Release(ctx, "sess-a", []string{path}, "job-a"))
		out, err = manager.Reserve(ctx, "sess-b", []string{path}, "job-b")
		testutil.FailErr(t, "reserve released spelling", err)
		if !slices.Equal(out.Reserved, []string{path}) {
			t.Fatalf("after releasing %q reserved %q", path, out.Reserved)
		}
	}
	for _, path := range []string{"../z", "..\\z", "/z", ".", "bad\x00name"} {
		if _, err := manager.Reserve(ctx, "sess-a", []string{path}, "job-a"); err == nil {
			t.Errorf("accepted %q", path)
		}
	}
}
