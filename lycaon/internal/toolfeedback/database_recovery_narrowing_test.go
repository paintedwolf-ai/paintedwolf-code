package toolfeedback

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/anchorcatalog"
	"github.com/lycaon/lycaon/internal/configlayout"
	"github.com/lycaon/lycaon/internal/guidance"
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

type narrowingRegistry struct{ inv workspace.Inventory }

func (r narrowingRegistry) WithInventory(_ context.Context, fn func(workspace.Inventory) error) error {
	return fn(r.inv)
}

func newDatabaseRecoveryNarrowingFixture(t *testing.T) (context.Context, *toolrejection.ToolReject, []string, *toolcontract.CommandEffects) {
	t.Helper()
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

	roots := []workspace.Root{{ID: "ro", Label: "readonly", Variable: "readonly", Authority: "one", Visible: true, ReadOnly: true}}
	var wantRoots []string
	for i := range toolrejection.DatabaseVisibleCap + 2 {
		id := fmt.Sprintf("w%d", i)
		roots = append(roots, workspace.Root{ID: id, Label: id, Variable: id, Authority: "one", Visible: true})
		if i < toolrejection.DatabaseVisibleCap {
			wantRoots = append(wantRoots, recordrelations.QuotedOperand("db", id+".db"))
		}
	}
	dir := filepath.Join(t.TempDir(), "private")
	testutil.FailErr(t, "private dir", os.MkdirAll(dir, 0o700))
	d := workspace.NewDirectory(dir, nil)
	t.Cleanup(func() { testutil.FailErr(t, "close directory", d.Close()) })
	scope := workspace.Scope{Project: "p", Session: "s1", Actor: "agent"}
	frame, err := d.Capture(ctx, narrowingRegistry{workspace.Inventory{Scope: scope, Roots: roots}}, scope)
	testutil.FailErr(t, "capture", err)
	roEntry, err := frame.Lookup("readonly.db")
	testutil.FailErr(t, "lookup readonly", err)

	var producerTC tools.ToolContext
	producerTC.Identity.SessionID = "s1"
	producerTC.Identity.Agent = "writable"
	producerTC.Host.Databases = frame
	reject := &toolrejection.ToolReject{
		Code: policycode.CommandDatabaseOperandProtected,
		Data: map[string]any{
			"database_copy":       true,
			"database_roots":      []string{"@db/stale.db"},
			"database_roots_more": 99,
			"database_discovery":  "@db/stale.db",
			"database_save":       true,
			"database_writable":   true,
			"database_python":     true,
		},
		DatabaseRecovery: projectpaths.DatabaseRecovery(producerTC, boundary, &roEntry, ""),
	}
	return ctx, reject, wantRoots, &profileEffects
}

// Delivering the same original rejection (created in a writable Agent turn)
// after narrowing to Ask mode, read-only reach, independent revocation of
// ordinary save vs SQL write, narrowing command/sqlite3 while Python remains
// callable, or revoked authority must derive every recovery fact from live
// recipient capabilities and never offer a revoked route on delivery.
func TestDatabaseRecoveryNarrowingDropsWritableRoots(t *testing.T) {
	ctx, reject, wantRoots, profileEffects := newDatabaseRecoveryNarrowingFixture(t)

	fullReach := promptstest.StockToolReach(t, "command", "python").WithProgramTable(
		promptstest.DatabasePrograms(
			recordrelations.Reach{},
			map[string]bool{"sqlite3": true},
			map[string]map[string]bool{"sqlite3": {"query": true, "session": true}},
		).WithRedirectPublication(true),
	)
	// Redirect publication allowed WITHOUT tee and WITHOUT sqlite3 session:
	// proves ordinary output save derives from RedirectPublication, not tee or writable SQL.
	saveOnlyNoTeeReach := promptstest.StockToolReach(t, "command", "python").WithProgramTable(
		promptstest.DatabasePrograms(
			recordrelations.Reach{},
			map[string]bool{"sqlite3": true},
			map[string]map[string]bool{"sqlite3": {"query": true}},
		).WithRedirectPublication(true),
	)
	// tee present and writable SQL allowed, WITHOUT RedirectPublication:
	// proves tee alone cannot grant database_save while writable SQL stays independent.
	sqlWriteWithTeeNoRedirectReach := promptstest.StockToolReach(t, "command", "python").WithProgramTable(
		promptstest.DatabasePrograms(
			recordrelations.Reach{},
			map[string]bool{"sqlite3": true, "tee": true},
			map[string]map[string]bool{"sqlite3": {"query": true, "session": true}, "tee": {"each-target": true}},
		).WithRedirectPublication(false),
	)
	// Deferred/loadable command route with RedirectPublication still preserves save and discovery.
	loadableCommandReach := promptstest.StockToolReach(t, "request_tools", "command").WithProgramTable(
		promptstest.DatabasePrograms(
			recordrelations.Reach{},
			map[string]bool{"sqlite3": true},
			map[string]map[string]bool{"sqlite3": {"query": true}},
		).WithRedirectPublication(true),
	)
	readOnlyReach := promptstest.StockToolReach(t, "command", "python").WithProgramTable(
		promptstest.DatabasePrograms(recordrelations.Reach{}, map[string]bool{"sqlite3": true}, map[string]map[string]bool{"sqlite3": {"query": true}}).WithRedirectPublication(false),
	)
	pythonOnlyReach := promptstest.StockToolReach(t, "python")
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

	// 1. Writable Agent recipient sees ordinary save=true, capped writable roots in order, and writable=false (roEntry).
	gc := deliver("s1", "writable", string(api.SessionModeAgent), fullReach)
	gotRoots, _ := gc.ObservationData["database_roots"].([]string)
	if gc.ObservationData["database_save"] != true || gc.ObservationData["database_writable"] != false || !slices.Equal(gotRoots, wantRoots) || gc.ObservationData["database_roots_more"] != 2 {
		t.Fatalf("writable agent: save=%v writable=%v roots=%v more=%v", gc.ObservationData["database_save"], gc.ObservationData["database_writable"], gotRoots, gc.ObservationData["database_roots_more"])
	}

	// 2. Read-only SQL + RedirectPublication without tee: ordinary save=true while SQL write roots are empty.
	gc = deliver("s1", "writable", string(api.SessionModeAgent), saveOnlyNoTeeReach)
	gotRoots, _ = gc.ObservationData["database_roots"].([]string)
	if gc.ObservationData["database_save"] != true || gc.ObservationData["database_writable"] != false || len(gotRoots) != 0 || gc.ObservationData["database_roots_more"] != 0 {
		t.Fatalf("save-only (no tee) reach: save=%v writable=%v roots=%v more=%v", gc.ObservationData["database_save"], gc.ObservationData["database_writable"], gotRoots, gc.ObservationData["database_roots_more"])
	}

	// 3. Revoke RedirectPublication while keeping tee and writable SQL: save=false while writable roots stay projected.
	gc = deliver("s1", "writable", string(api.SessionModeAgent), sqlWriteWithTeeNoRedirectReach)
	gotRoots, _ = gc.ObservationData["database_roots"].([]string)
	if gc.ObservationData["database_save"] != false || !slices.Equal(gotRoots, wantRoots) || gc.ObservationData["database_roots_more"] != 2 {
		t.Fatalf("sql-write + tee without redirect reach: save=%v roots=%v more=%v", gc.ObservationData["database_save"], gotRoots, gc.ObservationData["database_roots_more"])
	}

	// 3b. Loadable command route preserves discovery and save when RedirectPublication holds.
	gc = deliver("s1", "writable", string(api.SessionModeAgent), loadableCommandReach)
	if gc.ObservationData["database_save"] != true || gc.ObservationData["database_discovery"] == "" {
		t.Fatalf("loadable command reach: save=%v discovery=%q", gc.ObservationData["database_save"], gc.ObservationData["database_discovery"])
	}

	// 4. Same rejection delivered after narrowing to Ask mode drops both ordinary save and writable roots.
	gc = deliver("s1", "writable", string(api.SessionModeAsk), fullReach)
	gotRoots, _ = gc.ObservationData["database_roots"].([]string)
	if gc.ObservationData["database_save"] != false || gc.ObservationData["database_writable"] != false || len(gotRoots) != 0 || gc.ObservationData["database_roots_more"] != 0 {
		t.Fatalf("narrowed to Ask: save=%v writable=%v roots=%v more=%v", gc.ObservationData["database_save"], gc.ObservationData["database_writable"], gotRoots, gc.ObservationData["database_roots_more"])
	}

	// 5. Same rejection delivered with read-only command reach drops both ordinary save and writable roots.
	gc = deliver("s1", "writable", string(api.SessionModeAgent), readOnlyReach)
	gotRoots, _ = gc.ObservationData["database_roots"].([]string)
	if gc.ObservationData["database_save"] != false || gc.ObservationData["database_writable"] != false || len(gotRoots) != 0 || gc.ObservationData["database_roots_more"] != 0 {
		t.Fatalf("narrowed to read-only reach: save=%v writable=%v roots=%v more=%v", gc.ObservationData["database_save"], gc.ObservationData["database_writable"], gotRoots, gc.ObservationData["database_roots_more"])
	}

	// 6. Narrowing command/sqlite3 away while Python remains available drops database_python and database_discovery.
	pyReject := &toolrejection.ToolReject{
		Code: policycode.CommandDatabaseOperandProtected,
		Data: map[string]any{"database_raw_read": true},
		DatabaseRecovery: func(context.Context, string, string) (toolrejection.DatabaseRecovery, bool) {
			return toolrejection.DatabaseRecovery{Discovery: recordrelations.QuotedOperand("db", "w0.db"), Namespace: workspace.QuotedNamespace("db"), Visible: wantRoots, Python: true}, true
		},
	}
	pyGC := oar.NewGuardContext()
	pyGC.Session.SessionID, pyGC.Session.SessionMode, pyGC.Session.PermissionProfile = "s1", string(api.SessionModeAgent), "writable"
	pyGC.Reach = pythonOnlyReach
	ApplyToolRejectObservations(pyGC, pyReject)
	applyDatabaseRecovery(ctx, pyGC, "writable", pyReject)
	if pyGC.ObservationData["database_python"] != false || pyGC.ObservationData["database_discovery"] != "" {
		t.Fatalf("python-only without command/sqlite3: python=%v discovery=%q", pyGC.ObservationData["database_python"], pyGC.ObservationData["database_discovery"])
	}

	// 7. Same rejection delivered after boundary profile narrows to read-only drops both ordinary save and writable roots.
	*profileEffects, _ = toolcontract.NewCommandEffects(toolcontract.CommandReadOnly)
	gc = deliver("s1", "writable", string(api.SessionModeAgent), fullReach)
	gotRoots, _ = gc.ObservationData["database_roots"].([]string)
	if gc.ObservationData["database_save"] != false || gc.ObservationData["database_writable"] != false || len(gotRoots) != 0 || gc.ObservationData["database_roots_more"] != 0 {
		t.Fatalf("narrowed boundary profile: save=%v writable=%v roots=%v more=%v", gc.ObservationData["database_save"], gc.ObservationData["database_writable"], gotRoots, gc.ObservationData["database_roots_more"])
	}
	*profileEffects = toolcontract.AllCommandEffects()

	// 8. Same rejection delivered after revoking session or tool reach scrubs all recovery facts.
	for _, tc := range []struct {
		name    string
		session string
		reach   toolreach.Request
	}{
		{"wrong-session", "other", fullReach},
		{"no-tools", "s1", noToolReach},
	} {
		gc = deliver(tc.session, "writable", string(api.SessionModeAgent), tc.reach)
		for _, key := range []string{"database_roots", "database_roots_more", "database_discovery", "database_save", "database_writable", "database_python"} {
			if _, present := gc.ObservationData[key]; present {
				t.Fatalf("%s: stale %s survived: %v", tc.name, key, gc.ObservationData[key])
			}
		}
	}
}

// Real BlockPlane delivery with revoked command/sqlite3 reach must offer zero
// managed next-step calls even when Python remains callable.
func TestDatabaseRecoveryRevokedDeliveryOffersNoRoute(t *testing.T) {
	ctx := sandbox.WithSessionID(t.Context(), "s1")
	pyReject := &toolrejection.ToolReject{
		Code: policycode.CommandDatabaseOperandProtected,
		Data: map[string]any{"database_raw_read": true},
		DatabaseRecovery: func(context.Context, string, string) (toolrejection.DatabaseRecovery, bool) {
			return toolrejection.DatabaseRecovery{
				Discovery: recordrelations.QuotedOperand("db", "w0.db"),
				Namespace: workspace.QuotedNamespace("db"),
				Visible:   []string{recordrelations.QuotedOperand("db", "w0.db")},
				Python:    true,
			}, true
		},
	}

	testutil.FailErr(t, "anchors", anchorcatalog.InstallBundled())
	loader, err := oar.NewLoader(filepath.Join(configlayout.FindModuleRoot(), "..", "schemas"))
	testutil.FailErr(t, "load", err)
	rules, err := loader.LoadEffectivePolicy()
	testutil.FailErr(t, "policy", err)
	pipeline := oar.NewGuardPipeline(rules, loader, oar.NewCounterStore())
	pipeline.EnableAnchor(oar.AnchorToolRejected)
	cfg, err := guidance.LoadHintConfigStock()
	testutil.FailErr(t, "hints", err)
	bp := &BlockPlane{Pipeline: pipeline, Renderer: oar.NewRenderer(guidance.NewStaticRejectFormatter(cfg), nil)}
	var observed []oar.ResolvedSteps
	oar.ActiveNextStepObservers.Store(t.Name(), oar.NextStepObserver(func(r *oar.Rule, steps oar.ResolvedSteps) {
		if r.ID == policycode.CommandDatabaseOperandProtected.String() {
			observed = append(observed, steps)
		}
	}))
	t.Cleanup(func() { oar.ActiveNextStepObservers.Delete(t.Name()) })
	revokedCtx := toolreach.WithRequest(ctx, promptstest.StockToolReach(t, "python"))
	refused := bp.RejectFromObservation(revokedCtx, oar.AnchorToolRejected, "command", "writable", map[string]any{"command": `cat "$db/w0.db"`}, pyReject)
	if refused == nil || len(observed) != 1 || len(observed[0].Calls) != 0 {
		t.Fatalf("revoked delivery offered managed route: err=%v observed=%+v", refused, observed)
	}
}

// Writable SQL authority (Save=false, Writable=true) must project writable
// database facts independently of ordinary output save permission.
func TestDatabaseRecoveryWritableSQLIndependentOfSave(t *testing.T) {
	ctx := sandbox.WithSessionID(t.Context(), "s1")
	w0 := recordrelations.QuotedOperand("db", "w0.db")
	reject := &toolrejection.ToolReject{
		Code: policycode.CommandDatabaseOperandProtected,
		Data: map[string]any{"database_raw_read": true},
		DatabaseRecovery: func(context.Context, string, string) (toolrejection.DatabaseRecovery, bool) {
			return toolrejection.DatabaseRecovery{
				Discovery: w0,
				Namespace: workspace.QuotedNamespace("db"),
				Visible:   []string{w0},
				Roots:     []string{w0},
				Save:      false,
				Writable:  true,
			}, true
		},
	}
	gc := oar.NewGuardContext()
	gc.Session.SessionID, gc.Session.SessionMode, gc.Session.PermissionProfile = "s1", string(api.SessionModeAgent), "writable"
	gc.Reach = promptstest.StockToolReach(t, "command", "python").WithProgramTable(
		promptstest.DatabasePrograms(
			recordrelations.Reach{},
			map[string]bool{"sqlite3": true},
			map[string]map[string]bool{"sqlite3": {"query": true, "session": true}},
		).WithRedirectPublication(true),
	)
	ApplyToolRejectObservations(gc, reject)
	applyDatabaseRecovery(ctx, gc, "writable", reject)
	roots, _ := gc.ObservationData["database_roots"].([]string)
	if gc.ObservationData["database_save"] != false || gc.ObservationData["database_writable"] != true || !slices.Equal(roots, []string{w0}) {
		t.Fatalf("writable SQL without ordinary save: save=%v writable=%v roots=%v", gc.ObservationData["database_save"], gc.ObservationData["database_writable"], roots)
	}
}
