package watchqueries

import (
	"slices"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/hostzone"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/sqlshape"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/watch/queryengine"
)

func TestCalendarWatchKeepsRequestedZoneAndUsesResolvedEpoch(t *testing.T) {
	for _, zone := range []string{"Local", "local", "UTC", "America/New_York"} {
		t.Run(zone, func(t *testing.T) {
			f := newWatchEngineFixture(t)
			req := sqlshape.AnalyzeRequest{
				Database: "$db/records.db", Mode: sqlshape.ModeOccurrence, Since: sqlshape.SinceRetained,
				SQL: "SELECT zone, epoch FROM calendar WHERE zone = ? AND time = '09:00'", Params: []sqlshape.ParamValue{sqlshape.TextParam(zone)},
			}
			preview, err := f.engine.Preview(t.Context(), f.route, req)
			testutil.FailErr(t, "preview retained calendar", err)
			_, refusal := f.register(t, queryengine.RegisterInput{WatchID: "retained", Request: req})
			if refusal == nil || preview.Refusal == nil || refusal.Reason != sqlshape.RefusalSinceUnsupported || refusal.Reason != preview.Refusal.Reason {
				t.Fatalf("retained preview %v, registration %v", preview.Refusal, refusal)
			}

			req.Since = sqlshape.SinceStart
			preview, err = f.engine.Preview(t.Context(), f.route, req)
			testutil.FailErr(t, "preview calendar", err)
			if !preview.Admitted || !slices.Equal(preview.SinceOptions, []sqlshape.Since{sqlshape.SinceStart}) {
				t.Fatalf("calendar preview %+v", preview)
			}
			_, refusal = f.register(t, queryengine.RegisterInput{WatchID: "start", Request: req})
			if refusal != nil {
				t.Fatalf("calendar from start: %v", refusal)
			}
			due := f.dueAt(t, "start")
			loc, err := time.LoadLocation(hostzone.Resolve(zone))
			testutil.FailErr(t, "resolve zone", err)
			f.stepTo(t.Context(), due)
			if due.In(loc).Format("15:04") != "09:00" || len(f.fired) != 1 || len(f.fired[0].Rows) != 1 {
				t.Fatalf("delivery at %v: %+v", due, f.fired)
			}
			// The number of the instant stands before the selected columns.
			values := f.fired[0].Rows[0].Values
			if len(values) != 3 || values[1].Text != zone || values[2].Text != loc.String() {
				t.Fatalf("zone and epoch: %+v", values)
			}
		})
	}
}

func TestElapsedSQLAndSchedulerUseTheSameNumber(t *testing.T) {
	for _, tc := range []struct {
		operand string
		params  []sqlshape.ParamValue
		invalid bool
	}{
		{"'90000'", nil, false},
		{"'9e4'", nil, false},
		{"?", []sqlshape.ParamValue{sqlshape.TextParam("90000")}, false},
		{"?", []sqlshape.ParamValue{sqlshape.IntParam(90000)}, false},
		{"?", []sqlshape.ParamValue{sqlshape.RealParam(90000)}, false},
		{"'90000ms'", nil, true},
		{"?", []sqlshape.ParamValue{sqlshape.TextParam("later")}, true},
	} {
		f := newWatchEngineFixture(t)
		req := sqlshape.AnalyzeRequest{SQL: "SELECT ms FROM elapsed WHERE ms >= " + tc.operand, Params: tc.params}
		_, refusal := f.register(t, queryengine.RegisterInput{WatchID: "elapsed", Request: req})
		if tc.invalid {
			if refusal == nil || refusal.Reason != sqlshape.RefusalTimeShape {
				t.Errorf("%+v: refusal %v", tc, refusal)
			}
			continue
		}
		due := f.clock.now.Add(90 * time.Second)
		if refusal != nil || !f.dueAt(t, "elapsed").Equal(due) {
			t.Fatalf("%+v: refusal %v, want wake at %v", tc, refusal, due)
		}
		f.stepTo(t.Context(), due)
		if len(f.fired) != 1 {
			t.Errorf("%+v: deliveries %+v", tc, f.fired)
		}
	}
}

func TestRunningTasksKeepReadableRowsAndNameDamagedStarts(t *testing.T) {
	f := newWatchEngineFixture(t)
	ctx := t.Context()
	now := time.Now().UTC().Add(-time.Hour).Format(time.RFC3339Nano)
	for _, kind := range []string{"scan", "worker"} {
		for name, start := range map[string]any{"sound": now, "damaged": "not a timestamp", "absent": nil} {
			id := kind + "-" + name
			if kind == "worker" {
				f.seedJob(t, id)
				_, err := f.store.ExecContext(ctx, `UPDATE worker_jobs SET status = 'running', started_at = ? WHERE id = ?`, start, id)
				testutil.FailErr(t, "start worker", err)
				continue
			}
			_, err := f.store.ExecContext(ctx, `
				INSERT INTO code_scans (id, canonical_path, categories_json, status, created_at, reuse_key, started_at)
				VALUES (?, '/tmp/s', '["security"]', 'running', ?, ?, ?)`, id, now, id, start)
			testutil.FailErr(t, "seed scan", err)
			_, err = f.store.ExecContext(ctx, `INSERT INTO session_scan_bindings (session_id, scan_id, created_at) VALUES (?, ?, ?)`, f.route.SessionID, id, now)
			testutil.FailErr(t, "bind scan", err)
		}
		rows, gaps := f.managedRead(t, "$db/records.db", "SELECT id FROM tasks WHERE kind = '"+kind+"' AND running_ms > 60000")
		if len(rows) != 1 || rows[0][0].Text != kind+"-sound" || len(gaps) != 1 || gaps[0].Reason != recordrelations.ReasonUnreadable || gaps[0].Subject != kind+"-damaged" {
			t.Fatalf("%s: rows %+v, gaps %+v", kind, rows, gaps)
		}
	}
}
