package toolfeedback

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/anchorcatalog"
	"github.com/lycaon/lycaon/internal/configlayout"
	"github.com/lycaon/lycaon/internal/howl/workspace"
	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/prompts/promptstest"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolreach"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
	"github.com/lycaon/lycaon/pkg/api"
)

// COMMAND_RECORDS_READ_ONLY must project exact typed database_roots and
// database_roots_more facts for a writable Agent recipient, scrub stale planted
// values, and drop both facts when the same original rejection is delivered
// after narrowing to Ask mode, read-only profile, read-only reach, or revoked
// authority.
func TestRecordsReadOnlyProjectionFactsAndNarrowing(t *testing.T) {
	ctx := sandbox.WithSessionID(t.Context(), "s1")
	testutil.FailErr(t, "anchors", anchorcatalog.InstallBundled())
	loader, err := oar.NewLoader(filepath.Join(configlayout.FindModuleRoot(), "..", "schemas"))
	testutil.FailErr(t, "oar loader", err)
	rules, err := loader.LoadEffectivePolicy()
	testutil.FailErr(t, "policy", err)
	pipeline := oar.NewGuardPipeline(rules, loader, oar.NewCounterStore())
	pipeline.EnableAnchor(oar.AnchorToolRejected)

	roEffects, err := toolcontract.NewCommandEffects(toolcontract.CommandReadOnly)
	testutil.FailErr(t, "ro effects", err)
	boundary := sandbox.NewBoundary(sandbox.Config{}, []sandbox.ToolProfile{
		{ID: "writable", Tools: map[string]bool{"command": true}, CommandEffects: toolcontract.AllCommandEffects()},
		{ID: "readonly", Tools: map[string]bool{"command": true}, CommandEffects: roEffects},
	})

	const omitted = 7
	roots := []workspace.Root{{ID: "ro", Label: "records", Variable: "records", Authority: "one", Visible: true, ReadOnly: true}}
	var wantRoots []string
	for i := range toolrejection.DatabaseVisibleCap + omitted {
		id := fmt.Sprintf("w%d", i)
		roots = append(roots, workspace.Root{ID: id, Label: id, Variable: id, Authority: "one", Visible: true})
		if i < toolrejection.DatabaseVisibleCap {
			wantRoots = append(wantRoots, recordrelations.QuotedOperand("db", id+".db"))
		}
	}
	scope := workspace.Scope{Project: "p", Session: "s1", Actor: "agent"}
	reg := &narrowingRegistry{inv: workspace.Inventory{Scope: scope, Roots: roots}}
	dir := filepath.Join(t.TempDir(), "private")
	testutil.FailErr(t, "private dir", os.MkdirAll(dir, 0o700))
	d := workspace.NewDirectory(dir, nil)
	t.Cleanup(func() { testutil.FailErr(t, "close directory", d.Close()) })
	frame, err := d.Capture(ctx, reg, scope)
	testutil.FailErr(t, "capture", err)
	recordsEntry, err := frame.Lookup("records.db")
	testutil.FailErr(t, "lookup records", err)

	var tc tools.ToolContext
	tc.Identity.SessionID = "s1"
	tc.Identity.Agent = "writable"
	tc.Host.Databases = frame

	orig := &toolrejection.ToolReject{
		Code: policycode.CommandRecordsReadOnly,
		Data: map[string]any{
			"database_statement":  1,
			"database_roots":      []string{"@db/hidden-label.db"},
			"database_roots_more": 13,
		},
		NoFallback:       true,
		DatabaseRecovery: projectpaths.DatabaseRecovery(tc, boundary, &recordsEntry, ""),
	}

	writableReach := promptstest.StockToolReach(t, "command").WithProgramTable(
		promptstest.DatabasePrograms(
			recordrelations.Reach{},
			map[string]bool{"sqlite3": true},
			map[string]map[string]bool{"sqlite3": {"query": true, "session": true}},
		),
	)
	readOnlyReach := promptstest.StockToolReach(t, "command").WithProgramTable(
		promptstest.DatabasePrograms(
			recordrelations.Reach{},
			map[string]bool{"sqlite3": true},
			map[string]map[string]bool{"sqlite3": {"query": true}},
		),
	)

	project := func(session, profile, mode string, reach toolreach.Request) (*oar.GuardContext, *oar.Decision) {
		t.Helper()
		gc := oar.NewGuardContext()
		gc.ObserveToolCall("command", map[string]any{"command": `sqlite3 "$db/records.db" 'DELETE FROM messages'`})
		gc.Session.SessionID = session
		gc.Session.SessionMode = mode
		gc.Session.PermissionProfile = profile
		gc.Reach = reach
		ApplyToolRejectObservations(gc, orig)
		applyDatabaseRecovery(ctx, gc, profile, orig)
		res, err := pipeline.EvaluateBlock(ctx, oar.AnchorToolRejected, gc)
		testutil.FailErr(t, "evaluate block", err)
		if res == nil || !res.Enforced || res.Decision == nil || res.Decision.Code != policycode.CommandRecordsReadOnly {
			t.Fatalf("session=%s profile=%s mode=%s: unexpected decision %+v", session, profile, mode, res)
		}
		return gc, res.Decision
	}

	assertDropped := func(label string, gc *oar.GuardContext) {
		t.Helper()
		gotRoots, _ := gc.ObservationData["database_roots"].([]string)
		gotMore, _ := gc.ObservationData["database_roots_more"].(int)
		if len(gotRoots) != 0 || gotMore != 0 || gc.ObservationData["database_writable"] == true {
			t.Fatalf("%s leaked writable facts: roots=%v more=%d writable=%v", label, gotRoots, gotMore, gc.ObservationData["database_writable"])
		}
	}

	// 1. Writable Agent recipient gets exact typed roots list in order and exact omitted count.
	gc, _ := project("s1", "writable", string(api.SessionModeAgent), writableReach)
	gotRoots, _ := gc.ObservationData["database_roots"].([]string)
	gotMore, _ := gc.ObservationData["database_roots_more"].(int)
	if !slices.Equal(gotRoots, wantRoots) || gotMore != omitted || gc.ObservationData["database_writable"] != false {
		t.Fatalf("writable agent facts: roots=%v (want %v) more=%d (want %d) writable=%v", gotRoots, wantRoots, gotMore, omitted, gc.ObservationData["database_writable"])
	}

	// 2. Narrowed to Ask mode: no writable roots or omitted count.
	gc, _ = project("s1", "writable", string(api.SessionModeAsk), writableReach)
	assertDropped("narrowed Ask", gc)

	// 3. Narrowed to read-only profile: no writable roots or omitted count.
	gc, _ = project("s1", "readonly", string(api.SessionModeAgent), writableReach)
	assertDropped("narrowed read-only profile", gc)

	// 4. Narrowed to read-only sqlite3 reach: no writable roots or omitted count.
	gc, _ = project("s1", "writable", string(api.SessionModeAgent), readOnlyReach)
	assertDropped("narrowed read-only reach", gc)

	// 5. Narrowed to revoked authority (session mismatch): no writable roots or omitted count.
	gc, _ = project("other-session", "writable", string(api.SessionModeAgent), writableReach)
	assertDropped("revoked session", gc)
}
