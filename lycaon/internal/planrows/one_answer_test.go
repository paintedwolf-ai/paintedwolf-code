package planrows_test

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/coordinator/surfacecatalog"
	"github.com/lycaon/lycaon/internal/planrows"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/progress"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native/reporting"
	"github.com/lycaon/lycaon/internal/toolschema"
)

// tool calls update_progress for the session's plan.
func (f *fixture) tool(args map[string]any) error {
	handler := reporting.ProgressHandler(f.plans, nil)
	tc := tools.ToolContext{Identity: tools.InvocationIdentity{SessionID: f.session}}
	tc.Turn.UserIntentID, tc.Turn.TurnSurfaceID = f.turn, f.surface
	_, err := handler(f.t.Context(), args, tc)
	return err
}

func code(err error) policycode.Code {
	if reject := toolrejection.AsToolReject(err); reject != nil {
		return reject.Code
	}
	return policycode.Code{}
}

// change is one edit of a plan as the tool and as rows write it. Closing says
// that it only closes items.
type change struct {
	name    string
	closing bool
	tool    map[string]any
	rows    func(*fixture) []recordrelations.WriteRequest
}

func changes(t *testing.T) []change {
	plan, ok := recordrelations.Lookup(string(recordrelations.Plan))
	if !ok || plan.Write == nil {
		t.Fatal("the plan takes no writes")
	}
	list := func(row map[string]any) []any { return []any{row} }
	one := func(r func(*fixture) recordrelations.WriteRequest) func(*fixture) []recordrelations.WriteRequest {
		return func(f *fixture) []recordrelations.WriteRequest { return []recordrelations.WriteRequest{r(f)} }
	}
	objective := map[string]any{
		"artifact":  map[string]any{"kind": "source_tree", "identity": "tree", "version": "1"},
		"predicate": map[string]any{"kind": "suite", "selector": "./...", "expected": "pass"},
	}
	out := []change{
		{name: "add", tool: map[string]any{"add": list(map[string]any{"label": "more"})}, rows: one(func(f *fixture) recordrelations.WriteRequest {
			return f.item("more", "pending", nil)
		})},
		{name: "relabel", tool: map[string]any{"update": list(map[string]any{"id": "p1", "label": "other"})}, rows: one(func(f *fixture) recordrelations.WriteRequest {
			return f.update(0, map[string]any{"label": "other"})
		})},
		{name: "close and relabel", tool: map[string]any{"update": list(map[string]any{"id": "p1", "label": "other", "state": "done"})}, rows: one(func(f *fixture) recordrelations.WriteRequest {
			return f.update(0, map[string]any{"label": "other", "state": "done"})
		})},
		{name: "check an open item", tool: map[string]any{"update": list(map[string]any{"id": "p1", "state": "pending"}), "objective": objective}, rows: one(func(f *fixture) recordrelations.WriteRequest {
			return f.check(1)
		})},
		{name: "check a done item", tool: map[string]any{"update": list(map[string]any{"id": "p2", "state": "done"}), "objective": objective}, rows: one(func(f *fixture) recordrelations.WriteRequest {
			return f.check(2)
		})},
		{name: "check an item given up", tool: map[string]any{"update": list(map[string]any{"id": "p3", "state": "na"}), "objective": objective}, rows: one(func(f *fixture) recordrelations.WriteRequest {
			return f.check(3)
		})},
		{name: "close and check", closing: true, tool: map[string]any{"update": list(map[string]any{"id": "p1", "state": "done"}), "objective": objective}, rows: func(f *fixture) []recordrelations.WriteRequest {
			return []recordrelations.WriteRequest{f.update(0, map[string]any{"state": "done"}), f.check(1)}
		}},
	}
	for at, from := range []string{"pending", "done", "na"} {
		for _, to := range plan.Write.Columns["state"].Values {
			if from == "pending" && to == "optional" {
				continue // The items behind it would be pending after an optional one.
			}
			out = append(out, change{
				name: from + " to " + to, closing: to == "done" || to == "na" || to == from,
				tool: map[string]any{"update": list(map[string]any{"id": fmt.Sprintf("p%d", at+1), "state": to})},
				rows: one(func(f *fixture) recordrelations.WriteRequest { return f.update(at, map[string]any{"state": to}) }),
			})
		}
	}
	return out
}

// What a turn may do to the plan follows from its surface. The tool and a row
// get the same answer for the same change, and leave the same plan.
func TestTheSurfaceOfATurnDecidesForToolAndRowsAlike(t *testing.T) {
	catalog, err := surfacecatalog.Load()
	testutil.FailErr(t, "load surfaces", err)
	all := changes(t)
	var sessions []string
	for i := range all {
		sessions = append(sessions, fmt.Sprintf("tool-%d", i), fmt.Sprintf("rows-%d", i))
	}
	for _, surface := range append(catalog.SurfaceIDs(), "") {
		t.Run("surface "+surface, func(t *testing.T) {
			f := newFixture(t, sessions...)
			reports := surfacecatalog.ExecutionMode(surface) == surfacecatalog.ExecutionModeWrapup
			for i, c := range all {
				seed := func(name string) progress.Snapshot {
					f.session, f.surface = name, ""
					testutil.FailErr(t, "seed plan", f.tool(map[string]any{"replace": []any{
						map[string]any{"label": "first"}, map[string]any{"label": "second", "state": "done"},
						map[string]any{"label": "third", "state": "na"},
					}}))
					f.surface = surface
					return f.snapshot()
				}
				before := seed(fmt.Sprintf("tool-%d", i))
				byTool := f.tool(c.tool)
				toolPlan := f.snapshot()
				seed(fmt.Sprintf("rows-%d", i))
				byRows := f.commit(c.rows(f)...)
				rowPlan := f.snapshot()

				if refused := reports && !c.closing; refused {
					if code(byTool) != policycode.ProgressSynthesisReconcileOnly || reason(byRows) != string(progress.WriteReportTurn) {
						t.Errorf("%s: the tool answers %v, the rows %v", c.name, byTool, byRows)
					}
					if !slices.Equal(labels(toolPlan), labels(before)) {
						t.Errorf("%s: a refused change left %v", c.name, labels(toolPlan))
					}
				} else if byTool != nil || byRows != nil {
					t.Errorf("%s: the tool answers %v, the rows %v", c.name, byTool, byRows)
				}
				same := slices.EqualFunc(toolPlan.Rows, rowPlan.Rows, func(a, b progress.Row) bool {
					return a.ID == b.ID && a.Label == b.Label && a.State == b.State && (a.Verification == nil) == (b.Verification == nil)
				})
				if !same {
					t.Errorf("%s: the tool left %+v, the rows %+v", c.name, toolPlan.Rows, rowPlan.Rows)
				}
			}
			f.session = sessions[1]
			err := f.commit(f.update(1, map[string]any{"position": int64(1)}))
			if moved := reason(err); reports != (moved == string(progress.WriteReportTurn)) || !reports && err != nil {
				t.Errorf("moving an item: %v", err)
			}
		})
	}
}

// Items that were given up take no room, so a session that cannot delete rows
// can go on planning.
func TestItemsGivenUpLeaveRoomForNewOnes(t *testing.T) {
	f := newFixture(t)
	add := map[string]func(int) error{
		"rows": func(n int) error {
			var out []recordrelations.WriteRequest
			for i := range n {
				out = append(out, f.item(fmt.Sprint("item ", i), "pending", nil))
			}
			return f.commit(out...)
		},
		"tool": func(n int) error {
			var out []any
			for i := range n {
				out = append(out, map[string]any{"label": fmt.Sprint("item ", i)})
			}
			return f.tool(map[string]any{"add": out})
		},
	}
	for _, name := range slices.Sorted(maps.Keys(add)) {
		t.Run(name, func(t *testing.T) {
			f.session = map[string]string{"rows": session, "tool": toolSession}[name]
			testutil.FailErr(t, "fill the plan", add[name](progress.MaxAuthorProgressRows))
			if err := add[name](1); reason(err) != string(progress.WriteTooManyRows) && code(err) != policycode.ProgressTooManyRows {
				t.Fatalf("one item too many: %v", err)
			}
			f.must(f.update(0, map[string]any{"state": "na"}), f.update(1, map[string]any{"state": "na"}))
			testutil.FailErr(t, "fill the room", add[name](2))
			if plan := f.snapshot(); len(progress.BuildDigest(plan).Steps) != len(plan.Rows) || len(plan.Rows) != progress.MaxAuthorProgressRows+2 {
				t.Fatalf("others see %d of %d items", len(progress.BuildDigest(plan).Steps), len(plan.Rows))
			}
			if err := add[name](1); err == nil {
				t.Fatal("the plan has no limit left")
			}
			if err := f.commit(f.update(0, map[string]any{"state": "pending"})); reason(err) != string(progress.WriteTooManyRows) {
				t.Fatalf("taking an item up again in a full plan: %v", err)
			}
		})
	}
}

// statedLimit is the longest text that the update_progress schema shows the model
// for a column of a check.
func statedLimit(t *testing.T, column string) int {
	t.Helper()
	schemas, err := toolschema.LoadBundled()
	testutil.FailErr(t, "load schemas", err)
	path := []string{"objective", "predicate", column}
	if part, ok := strings.CutPrefix(column, "artifact_"); ok {
		path = []string{"objective", "artifact", part}
	}
	node := schemas.Tools[toolcontract.ToolUpdateProgress].Schema
	for _, name := range path {
		props, _ := node["properties"].(map[string]any)
		node, _ = props[name].(map[string]any)
	}
	limit, err := strconv.Atoi(fmt.Sprint(node["maxLength"]))
	testutil.FailErr(t, "read the limit of "+column, err)
	return limit
}

// A text of a check may be as long as the model was told, in characters, whichever
// way the check is declared.
func TestACheckHasOneSetOfLimits(t *testing.T) {
	checks, ok := recordrelations.Lookup(string(recordrelations.PlanChecks))
	if !ok || checks.Write == nil {
		t.Fatal("plan checks take no writes")
	}
	f := newFixture(t)
	f.must(f.item("work", "pending", nil))
	f.session = toolSession
	f.must(f.item("work", "pending", nil))
	for column, spec := range checks.Write.Columns {
		if spec.Authority != recordrelations.ColumnAgent || !spec.KeepsText() {
			continue
		}
		limit := statedLimit(t, column)
		for _, length := range []int{1, limit, limit + 1} {
			text := strings.Repeat("é", length)
			if column == "expected" {
				text = strings.Repeat("x", length)
			}
			values := map[string]string{
				"artifact_identity": "tree", "artifact_version": "1", "selector": "form", "expected": "sent", column: text,
			}
			artifact := map[string]any{"kind": "deployment", "identity": values["artifact_identity"], "version": values["artifact_version"]}
			predicate := map[string]any{"kind": "transition", "selector": values["selector"], "expected": values["expected"]}
			for _, optional := range []string{"checker", "action_selector"} {
				if v, given := values[optional]; given {
					predicate[optional] = v
				}
			}
			f.session = toolSession
			byTool := f.tool(map[string]any{"replace": []any{map[string]any{"label": "work"}}, "objective": map[string]any{"artifact": artifact, "predicate": predicate}})
			f.session = session
			byRows := f.commit(f.check(1, func(row map[string]any) {
				row["kind"], row["artifact_kind"] = "transition", "deployment"
				for name, v := range values {
					row[name] = v
				}
			}))
			if length <= limit {
				if byTool != nil || byRows != nil {
					t.Errorf("%s of %d characters: the tool answers %v, the rows %v", column, length, byTool, byRows)
				}
			} else if code(byTool) != policycode.ToolArgsInvalid || reason(byRows) != string(progress.WriteCheckInvalid) {
				t.Errorf("%s of %d characters: the tool answers %v, the rows %v", column, length, byTool, byRows)
			}
		}
	}
}

// A statement that joins the plan and its checks reads both as they were at one
// moment, whatever is committed while it reads.
func TestAStatementReadsOneStateOfThePlan(t *testing.T) {
	f := newFixture(t)
	first := f.item("first", "pending", nil)
	f.must(first, f.check(first.ID.(int64)))
	var readers recordrelations.Readers
	planrows.Bind(&readers, f.plans, session, nil)
	statement := func() context.Context { return recordrelations.WithStatementScope(t.Context()) }
	orphans := func(items []recordrelations.PlanRow, checks []recordrelations.PlanChecksRow) error {
		for _, c := range checks {
			if !slices.ContainsFunc(items, func(p recordrelations.PlanRow) bool { return p.Id == c.PlanId }) {
				return fmt.Errorf("check %d belongs to an item that was not read", c.Id)
			}
		}
		return nil
	}
	ctx := statement()
	items, _, err := readers.Plan(ctx, recordrelations.Request{})
	testutil.FailErr(t, "read plan", err)
	second := f.item("second", "pending", nil)
	f.must(second, f.check(second.ID.(int64)))
	checks, _, checksErr := readers.PlanChecks(ctx, recordrelations.Request{})
	testutil.FailErr(t, "read plan_checks", errors.Join(checksErr, orphans(items, checks)))
	if len(items) != 1 || len(checks) != 1 {
		t.Fatalf("read %d items and %d checks, want one of each", len(items), len(checks))
	}
	ctx = statement()
	items, _, err = readers.Plan(ctx, recordrelations.Request{})
	testutil.FailErr(t, "read plan again", err)
	if len(items) != 2 {
		t.Fatalf("the next statement read %d items, want 2", len(items))
	}
}
