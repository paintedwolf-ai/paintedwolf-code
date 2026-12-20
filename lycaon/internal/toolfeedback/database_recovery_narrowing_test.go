package toolfeedback

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/howl/workspace"
	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/prompts/promptstest"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolreach"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
	"github.com/lycaon/lycaon/pkg/api"
)

type narrowingRegistry struct{ inv workspace.Inventory }

func (r narrowingRegistry) WithInventory(_ context.Context, fn func(workspace.Inventory) error) error {
	return fn(r.inv)
}

// Delivering the same original rejection (created in a writable Agent turn)
// after narrowing to Ask mode, read-only reach, a read-only profile, or
// revoked authority must never leak writable roots, omitted counts, or save
// authority from the producer's captured ToolContext.
func TestDatabaseRecoveryNarrowingDropsWritableRoots(t *testing.T) {
	ctx := sandbox.WithSessionID(t.Context(), "s1")
	profileEffects := toolcontract.AllCommandEffects()
	boundary := sandbox.NewBoundary(sandbox.Config{ProjectRootRequired: true}, nil)
	boundary.SetProfileSource(func(context.Context, string) []sandbox.ToolProfile {
		return []sandbox.ToolProfile{{
			ID:             "writable",
			Tools:          map[string]bool{"command": true, "python": true},
			CommandEffects: profileEffects,
		}}
	})

	roots := []workspace.Root{{ID: "ro", Label: "records", Variable: "records", Authority: "one", Visible: true, ReadOnly: true}}
	var wantRoots []string
	for i := range toolrejection.DatabaseVisibleCap + 2 {
		id := fmt.Sprintf("w%d", i)
		roots = append(roots, workspace.Root{ID: id, Label: id, Variable: id, Authority: "one", Visible: true})
		if i < toolrejection.DatabaseVisibleCap {
			wantRoots = append(wantRoots, workspace.QuotedOperand("db", id+".db"))
		}
	}
	dir := filepath.Join(t.TempDir(), "private")
	testutil.FailErr(t, "private dir", os.MkdirAll(dir, 0o700))
	d := workspace.NewDirectory(dir, nil)
	t.Cleanup(func() { testutil.FailErr(t, "close directory", d.Close()) })
	scope := workspace.Scope{Project: "p", Session: "s1", Actor: "agent"}
	frame, err := d.Capture(ctx, narrowingRegistry{workspace.Inventory{Scope: scope, Roots: roots}}, scope)
	testutil.FailErr(t, "capture", err)
	roEntry, err := frame.Lookup("records.db")
	testutil.FailErr(t, "lookup records", err)

	// Build ONE rejection in a writable Agent turn, with stale facts seeded.
	var producerTC tools.ToolContext
	producerTC.Identity.SessionID = "s1"
	producerTC.Identity.Agent = "writable"
	producerTC.Host.Databases = frame
	reject := &toolrejection.ToolReject{
		Code: projectpaths.DatabaseOperandProtectedCode,
		Data: map[string]any{
			"database_roots":      []string{"@db/stale.db"},
			"database_roots_more": 99,
			"database_discovery":  "@db/stale.db",
			"database_save":       true,
			"database_writable":   true,
		},
		DatabaseRecovery: projectpaths.DatabaseRecovery(producerTC, boundary, &roEntry, ""),
	}

	writableReach := promptstest.StockToolReach(t, "command", "python").WithProgramTable(
		toolreach.NewProgramTable(map[string]bool{"sqlite3": true}, map[string]map[string]bool{"sqlite3": {"query": true, "session": true}}),
	)
	readOnlyReach := promptstest.StockToolReach(t, "command", "python").WithProgramTable(
		toolreach.NewProgramTable(map[string]bool{"sqlite3": true}, map[string]map[string]bool{"sqlite3": {"query": true}}),
	)
	noToolReach := promptstest.StockToolReach(t)

	deliver := func(session, profile, mode string, reach toolreach.Request) *oar.GuardContext {
		gc := oar.NewGuardContext()
		gc.Session.SessionID = session
		gc.Session.SessionMode = mode
		gc.Session.PermissionProfile = profile
		gc.Reach = reach
		ApplyToolRejectObservations(gc, reject)
		applyDatabaseRecovery(ctx, gc, profile, reject)
		return gc
	}

	// 1. Writable Agent recipient sees the capped writable roots in order.
	gc := deliver("s1", "writable", string(api.SessionModeAgent), writableReach)
	gotRoots, _ := gc.ObservationData["database_roots"].([]string)
	if gc.ObservationData["database_save"] != true || !slices.Equal(gotRoots, wantRoots) || gc.ObservationData["database_roots_more"] != 2 {
		t.Fatalf("writable agent: save=%v roots=%v more=%v", gc.ObservationData["database_save"], gotRoots, gc.ObservationData["database_roots_more"])
	}

	// 2. Same rejection delivered after narrowing to Ask mode drops writable roots.
	gc = deliver("s1", "writable", string(api.SessionModeAsk), writableReach)
	gotRoots, _ = gc.ObservationData["database_roots"].([]string)
	if gc.ObservationData["database_save"] != false || gc.ObservationData["database_writable"] != false || len(gotRoots) != 0 || gc.ObservationData["database_roots_more"] != 0 {
		t.Fatalf("narrowed to Ask: save=%v writable=%v roots=%v more=%v", gc.ObservationData["database_save"], gc.ObservationData["database_writable"], gotRoots, gc.ObservationData["database_roots_more"])
	}

	// 3. Same rejection delivered with read-only command reach drops writable roots.
	gc = deliver("s1", "writable", string(api.SessionModeAgent), readOnlyReach)
	gotRoots, _ = gc.ObservationData["database_roots"].([]string)
	if gc.ObservationData["database_save"] != false || gc.ObservationData["database_writable"] != false || len(gotRoots) != 0 || gc.ObservationData["database_roots_more"] != 0 {
		t.Fatalf("narrowed to read-only reach: save=%v writable=%v roots=%v more=%v", gc.ObservationData["database_save"], gc.ObservationData["database_writable"], gotRoots, gc.ObservationData["database_roots_more"])
	}

	// 4. Same rejection delivered after boundary profile narrows to read-only drops writable roots.
	profileEffects, _ = toolcontract.NewCommandEffects(toolcontract.CommandReadOnly)
	gc = deliver("s1", "writable", string(api.SessionModeAgent), writableReach)
	gotRoots, _ = gc.ObservationData["database_roots"].([]string)
	if gc.ObservationData["database_save"] != false || gc.ObservationData["database_writable"] != false || len(gotRoots) != 0 || gc.ObservationData["database_roots_more"] != 0 {
		t.Fatalf("narrowed boundary profile: save=%v writable=%v roots=%v more=%v", gc.ObservationData["database_save"], gc.ObservationData["database_writable"], gotRoots, gc.ObservationData["database_roots_more"])
	}
	profileEffects = toolcontract.AllCommandEffects()

	// 5. Same rejection delivered after revoking session or tool reach scrubs all recovery facts.
	for _, tc := range []struct {
		name    string
		session string
		reach   toolreach.Request
	}{
		{"wrong-session", "other", writableReach},
		{"no-tools", "s1", noToolReach},
	} {
		gc = deliver(tc.session, "writable", string(api.SessionModeAgent), tc.reach)
		for _, key := range []string{"database_roots", "database_roots_more", "database_discovery", "database_save", "database_writable"} {
			if _, present := gc.ObservationData[key]; present {
				t.Fatalf("%s: stale %s survived: %v", tc.name, key, gc.ObservationData[key])
			}
		}
	}
}
