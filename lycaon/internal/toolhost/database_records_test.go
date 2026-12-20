package toolhost

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/anchorcatalog"
	"github.com/lycaon/lycaon/internal/configlayout"
	"github.com/lycaon/lycaon/internal/curationctx"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/howl/shell"
	"github.com/lycaon/lycaon/internal/howl/workspace"
	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolfeedback"
	"github.com/lycaon/lycaon/internal/toolreach"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
)

// Every relation that requires a value stops with its own code, the value it
// lacked and the example its catalog entry builds.
func TestRecordsFilterRequiredFacts(t *testing.T) {
	seen := 0
	catalog, err := recordrelations.Load()
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range catalog.Names() {
		rel, _ := recordrelations.Lookup(string(name))
		for _, q := range rel.Requires {
			seen++
			cause := DatabaseStop(shell.RecordsFilterRequired, &shell.StatementError{Index: 2, Err: &recordrelations.FilterRequiredError{Relation: rel.Name, Column: q.Column}}, shell.Result{})
			if cause.Code != "COMMAND_RECORDS_FILTER_REQUIRED" || cause.Data["database_relation"] != string(rel.Name) ||
				cause.Data["records_required"] != q.Column || cause.Data["records_example"] != rel.Example() || cause.Data["database_statement"] != int64(2) {
				t.Errorf("%s.%s: %s %v", rel.Name, q.Column, cause.Code, cause.Data)
			}
		}
	}
	if seen == 0 {
		t.Fatal("no relation requires a value")
	}
}

func TestRecordsStopRecoveryTargetsAndPostCommitSafety(t *testing.T) {
	if !shell.RecordsReadOnly.RecoverySafeAfterCommit() || !shell.RecordsFilterRequired.RecoverySafeAfterCommit() {
		t.Fatal("record stops must be recovery-safe after earlier commits")
	}
	if shell.ReadOnly.RecoverySafeAfterCommit() || shell.UnknownObject.RecoverySafeAfterCommit() {
		t.Fatal("control failed: non-record stops must not be recovery-safe after earlier commits")
	}
	if rel, ok := shell.RecoveryTarget(shell.RecordsReadOnly, nil); !ok || rel != "" {
		t.Fatalf("RecordsReadOnly RecoveryTarget = (%q, %v), want (\"\", true)", rel, ok)
	}
	err := &shell.StatementError{Index: 1, Err: &recordrelations.FilterRequiredError{Relation: "observation_lines", Column: "handle_id"}}
	if rel, ok := shell.RecoveryTarget(shell.RecordsFilterRequired, err); !ok || rel != "observation_lines" {
		t.Fatalf("RecordsFilterRequired RecoveryTarget = (%q, %v), want (\"observation_lines\", true)", rel, ok)
	}
}

// Delivering the same original COMMAND_RECORDS_READ_ONLY rejection after
// narrowing to Ask mode, a read-only profile or revoked authority must emit no
// writable roots and no omitted count.
func TestRecordsReadOnlyNarrowingDropsWritableRoots(t *testing.T) {
	ctx := t.Context()
	testutil.FailErr(t, "anchors", anchorcatalog.InstallBundled())
	loader, err := oar.NewLoader(filepath.Join(configlayout.FindModuleRoot(), "..", "schemas"))
	testutil.FailErr(t, "oar loader", err)
	rules, err := loader.LoadEffectivePolicy()
	testutil.FailErr(t, "policy", err)
	pipeline := oar.NewGuardPipeline(rules, loader, oar.NewCounterStore())
	pipeline.EnableAnchor(oar.AnchorToolRejected)
	cfg, err := guidance.LoadHintConfigStock()
	testutil.FailErr(t, "hints", err)
	plane := &toolfeedback.BlockPlane{Pipeline: pipeline, Renderer: oar.NewRenderer(guidance.NewStaticRejectFormatter(cfg), nil)}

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
			wantRoots = append(wantRoots, workspace.QuotedOperand("db", id+".db"))
		}
	}
	scope := workspace.Scope{Project: "p", Session: "s1", Actor: "agent"}
	reg := &databaseRegistry{workspace.Inventory{Scope: scope, Roots: roots}}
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

	// One original rejection created in Agent mode with stale roots planted.
	orig := DatabaseStop(shell.RecordsReadOnly, &shell.StatementError{Index: 1, Err: nil}, shell.Result{Status: 1})
	orig.Data["database_roots"] = []string{"@db/hidden-label.db"}
	orig.Data["database_roots_more"] = 13
	orig.DatabaseRecovery = projectpaths.DatabaseRecovery(tc, boundary, &recordsEntry, "")

	cmdReach := toolreach.Offered([]string{"command"}).WithSchemas(map[string]map[string]any{
		"command": {"type": "object", "properties": map[string]any{"command": map[string]any{"type": "string"}}},
	}).WithProgramTable(
		toolreach.NewProgramTable(map[string]bool{"sqlite3": true}, map[string]map[string]bool{"sqlite3": {"query": true, "session": true}}),
	)

	deliver := func(mode, profile string) string {
		t.Helper()
		dctx := curationctx.WithSession(ctx, curationctx.Session{SessionID: "s1", Mode: mode})
		dctx = toolreach.WithRequest(dctx, cmdReach)
		rErr := plane.RejectObservation(dctx, "command", profile, map[string]any{"command": `sqlite3 "$db/records.db" 'DELETE FROM messages'`}, orig)
		ref, ok := guidance.RefusalFromError(rErr)
		if !ok || ref == nil {
			t.Fatalf("mode=%s profile=%s: expected refusal, got %v", mode, profile, rErr)
		}
		return ref.Feedback
	}

	checkOrder := func(body string, expected []string, more int) error {
		pos := 0
		for _, op := range expected {
			idx := strings.Index(body[pos:], op)
			if idx < 0 {
				return fmt.Errorf("missing %s in order", op)
			}
			pos += idx + len(op)
		}
		if more > 0 && !strings.Contains(body[pos:], strconv.Itoa(more)) {
			return fmt.Errorf("missing omitted count %d", more)
		}
		return nil
	}

	// 1. Original writable Agent recipient gets every capped root in order + omitted count, never stale roots.
	agentBody := deliver("agent", "writable")
	if strings.Contains(agentBody, "hidden-label") || strings.Contains(agentBody, "13") {
		t.Fatalf("stale database_roots survived scrub: %s", agentBody)
	}
	if err := checkOrder(agentBody, wantRoots, omitted); err != nil {
		t.Fatalf("writable agent delivery: %v\n%s", err, agentBody)
	}
	// Controls: dropping an interior operand or the omitted count fails checkOrder.
	if err := checkOrder(strings.ReplaceAll(agentBody, wantRoots[len(wantRoots)/2], ""), wantRoots, omitted); err == nil {
		t.Fatal("control failed: dropped interior operand passed")
	}
	if err := checkOrder(strings.ReplaceAll(agentBody, strconv.Itoa(omitted), ""), wantRoots, omitted); err == nil {
		t.Fatal("control failed: dropped omitted count passed")
	}

	// 2. Narrowed to Ask mode (same original rejection): no writable roots or omitted count.
	askBody := deliver("ask", "writable")
	for _, op := range wantRoots {
		if strings.Contains(askBody, op) {
			t.Fatalf("narrowed Ask delivery leaked writable root %s: %s", op, askBody)
		}
	}
	if strings.Contains(askBody, strconv.Itoa(omitted)) {
		t.Fatalf("narrowed Ask delivery leaked omitted count %d: %s", omitted, askBody)
	}

	// 3. Narrowed to read-only profile (same original rejection): no writable roots or omitted count.
	roBody := deliver("agent", "readonly")
	for _, op := range wantRoots {
		if strings.Contains(roBody, op) {
			t.Fatalf("narrowed read-only delivery leaked writable root %s: %s", op, roBody)
		}
	}

	// 4. Narrowed to revoked authority (roots detached): no writable roots or omitted count.
	reg.Inventory.Roots = nil
	revokedBody := deliver("agent", "writable")
	for _, op := range wantRoots {
		if strings.Contains(revokedBody, op) {
			t.Fatalf("revoked delivery leaked writable root %s: %s", op, revokedBody)
		}
	}
}
