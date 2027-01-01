package planrows_test

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/coordinator/surfacecatalog"
	"github.com/lycaon/lycaon/internal/planrows"
	"github.com/lycaon/lycaon/internal/progress"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/testutil"
)

// change is one edit of a plan. Closing says that it only closes items.
type change struct {
	name    string
	closing bool
	rows    func(*fixture) []recordrelations.WriteRequest
}

func changes(t *testing.T) []change {
	plan, ok := recordrelations.Lookup(string(recordrelations.Plan))
	if !ok || plan.Write == nil {
		t.Fatal("the plan takes no writes")
	}
	one := func(r func(*fixture) recordrelations.WriteRequest) func(*fixture) []recordrelations.WriteRequest {
		return func(f *fixture) []recordrelations.WriteRequest { return []recordrelations.WriteRequest{r(f)} }
	}
	out := []change{
		{name: "add", rows: one(func(f *fixture) recordrelations.WriteRequest { return f.item("more", "pending", nil) })},
		{name: "remove", rows: one(func(f *fixture) recordrelations.WriteRequest { return f.remove(1) })},
		{name: "relabel", rows: one(func(f *fixture) recordrelations.WriteRequest {
			return f.update(0, map[string]any{"label": "other"})
		})},
		{name: "move", rows: one(func(f *fixture) recordrelations.WriteRequest {
			return f.update(1, map[string]any{"position": int64(1)})
		})},
		{name: "close and relabel", rows: one(func(f *fixture) recordrelations.WriteRequest {
			return f.update(0, map[string]any{"label": "other", "state": "done"})
		})},
		{name: "check an open item", rows: one(func(f *fixture) recordrelations.WriteRequest { return f.check(1) })},
		{name: "check a done item", rows: one(func(f *fixture) recordrelations.WriteRequest { return f.check(2) })},
		{name: "check an item given up", rows: one(func(f *fixture) recordrelations.WriteRequest { return f.check(3) })},
		{name: "close and check", closing: true, rows: func(f *fixture) []recordrelations.WriteRequest {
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
				rows: one(func(f *fixture) recordrelations.WriteRequest { return f.update(at, map[string]any{"state": to}) }),
			})
		}
	}
	return out
}

// What a turn may do to the plan follows from its surface: one that writes the
// report only closes items, and every other one takes each change.
func TestTheSurfaceOfATurnDecidesWhatItMayChange(t *testing.T) {
	catalog, err := surfacecatalog.Load()
	testutil.FailErr(t, "load surfaces", err)
	all := changes(t)
	var sessions []string
	for i := range all {
		sessions = append(sessions, fmt.Sprintf("rows-%d", i))
	}
	for _, surface := range append(catalog.SurfaceIDs(), "") {
		t.Run("surface "+surface, func(t *testing.T) {
			f := newFixture(t, sessions...)
			reports := surfacecatalog.ExecutionMode(surface) == surfacecatalog.ExecutionModeWrapup
			for i, c := range all {
				f.session, f.surface = sessions[i], ""
				f.must(f.item("first", "pending", nil), f.item("second", "pending", nil), f.item("third", "pending", nil))
				f.must(f.update(1, map[string]any{"state": "done"}), f.update(2, map[string]any{"state": "na"}))
				f.surface = surface
				rows := c.rows(f) // A new row takes its number here, for good.
				before := f.snapshot()
				err := f.commit(rows...)
				if reports && !c.closing {
					if reason(err) != string(progress.WriteReportTurn) || !f.snapshot().Equal(before) {
						t.Errorf("%s: %v left %v", c.name, err, labels(f.snapshot()))
					}
				} else if err != nil {
					t.Errorf("%s: %v", c.name, err)
				}
			}
		})
	}
}

// Items that were given up take no room, and ones that were removed are gone.
func TestItemsThatEndLeaveRoomForNewOnes(t *testing.T) {
	f := newFixture(t)
	add := func(n int) error {
		var out []recordrelations.WriteRequest
		for i := range n {
			out = append(out, f.item(fmt.Sprint("item ", i), "pending", nil))
		}
		return f.commit(out...)
	}
	testutil.FailErr(t, "fill the plan", add(progress.MaxAuthorProgressRows))
	if err := add(1); reason(err) != string(progress.WriteTooManyRows) {
		t.Fatalf("one item too many: %v", err)
	}
	f.must(f.update(0, map[string]any{"state": "na"}), f.remove(1))
	testutil.FailErr(t, "fill the room", add(2))
	if plan := f.snapshot(); len(progress.BuildDigest(plan).Steps) != len(plan.Rows) || len(plan.Rows) != progress.MaxAuthorProgressRows+1 {
		t.Fatalf("others see %d of %d items", len(progress.BuildDigest(plan).Steps), len(plan.Rows))
	}
	if err := add(1); err == nil {
		t.Fatal("the plan has no limit left")
	}
	if err := f.commit(f.update(0, map[string]any{"state": "pending"})); reason(err) != string(progress.WriteTooManyRows) {
		t.Fatalf("taking an item up again in a full plan: %v", err)
	}
}

// A text of a check may be as long as its limit, in characters.
func TestACheckHoldsItsTextsToTheirLimits(t *testing.T) {
	checks, ok := recordrelations.Lookup(string(recordrelations.PlanChecks))
	if !ok || checks.Write == nil {
		t.Fatal("plan checks take no writes")
	}
	f := newFixture(t)
	f.must(f.item("work", "pending", nil))
	for column, spec := range checks.Write.Columns {
		if spec.Authority != recordrelations.ColumnAgent || !spec.KeepsText() {
			continue
		}
		limit := 512
		if column == "artifact_version" {
			limit = 128
		}
		for _, length := range []int{1, limit, limit + 1} {
			err := f.commit(f.check(1, func(row map[string]any) {
				row["kind"], row["artifact_kind"], row["selector"], row["expected"] = "transition", "deployment", "form", "sent"
				row[column] = strings.Repeat("é", length)
			}))
			if length <= limit && err != nil || length > limit && reason(err) != string(progress.WriteCheckInvalid) {
				t.Errorf("%s of %d characters: %v", column, length, err)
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
