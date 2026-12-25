package call_test

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/agentpresence"
	"github.com/lycaon/lycaon/internal/call"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/recordcommits"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
)

const reservationService = "reservations"

// reservationBench holds paths on sess-a for the jobs of workers that run in
// sess-b.
type reservationBench struct {
	db      *db.Store
	calls   *call.SQLManager
	rows    *call.ReservationRows
	records *recordcommits.Store
	shown   []string
	n       int
}

func newReservationBench(t *testing.T) *reservationBench {
	t.Helper()
	b := &reservationBench{db: openCallTestDB(t)}
	b.calls = call.NewSQLManager(b.db, call.StoreSessionLookup{Get: func(context.Context, string) (string, error) { return "/tmp/a", nil }})
	b.rows = call.NewReservationRows(b.calls, b)
	b.records = recordcommits.New(b.db, db.New(b.db), recordcommits.Options{Services: map[string]recordcommits.Service{reservationService: b.rows}})
	return b
}

func (b *reservationBench) WorkerReserved(_ context.Context, session string, targets []agentpresence.Target) {
	b.show("reserved", session, targets)
}

func (b *reservationBench) WorkerReleased(_ context.Context, session string, targets []agentpresence.Target) {
	b.show("released", session, targets)
}

func (b *reservationBench) show(what, session string, targets []agentpresence.Target) {
	for _, target := range targets {
		b.shown = append(b.shown, fmt.Sprintf("%s %s %s:%s", session, what, target.RootID, target.Path))
	}
}

func (b *reservationBench) preparers(job string) map[string]recordcommits.Preparer {
	return map[string]recordcommits.Preparer{reservationService: call.ReservationRowPreparer{Rows: b.rows, Tool: tools.ToolContext{
		Identity: tools.InvocationIdentity{SessionID: "sess-b", ParentSessionID: "sess-a", HandoffSessionID: "sess-a", HandoffAgentID: job, WorkerJobID: job},
		Source:   tools.InvocationSource{ActiveRootID: "root"},
	}}}
}

// commit applies rows as one commit of job's command.
func (b *reservationBench) commit(t *testing.T, job string, requests ...recordrelations.WriteRequest) ([]recordcommits.RowResult, error) {
	t.Helper()
	b.n++
	id := fmt.Sprintf("call-%d", b.n)
	c := b.records.Begin("sess-b", id, "sess-b")
	p, err := c.Propose(t.Context(), "op-"+id, requests, recordcommits.Admission{
		Admit: func(context.Context, []recordrelations.WriteRequest) (map[string]recordcommits.Preparer, error) {
			return b.preparers(job), nil
		},
	})
	if err != nil {
		return nil, err
	}
	record, err := c.Commit(t.Context(), p)
	if err != nil {
		return nil, err
	}
	return record.CommitOutcome.Rows, record.Err()
}

func (b *reservationBench) held(t *testing.T) []call.ActiveReservation {
	t.Helper()
	rows, err := b.calls.ListActiveReservations(t.Context(), "sess-a")
	testutil.FailErr(t, "list reservations", err)
	slices.SortFunc(rows, func(x, y call.ActiveReservation) int {
		return slices.Compare([]string{x.Path, x.Agent}, []string{y.Path, y.Agent})
	})
	return rows
}

func reserveRow(path string) recordrelations.WriteRequest {
	return recordrelations.WriteRequest{
		Relation: recordrelations.PathReservations, Service: reservationService, Op: recordrelations.RequestInsert, Settles: recordrelations.SettleCommit,
		Columns: []string{"path"}, Values: map[string]any{"path": path, "task_id": nil, "leg_label": nil},
	}
}

func releaseRow(path, job string) recordrelations.WriteRequest {
	return recordrelations.WriteRequest{
		Relation: recordrelations.PathReservations, Service: reservationService, Op: recordrelations.RequestDelete, Settles: recordrelations.SettleCommit,
		Before: map[string]any{"path": path, "task_id": job, "leg_label": nil},
	}
}

// Rows leave the reservations that the handoff tools leave, answer blocked for
// the same paths and refuse the same requests. A job changes only its own, and a
// merge releases them alike.
func TestReservationRowsAreTheToolsReservations(t *testing.T) {
	byTool, byRow := newReservationBench(t), newReservationBench(t)
	jobs := []string{"job-a", "job-b", "job-c"}
	paths := []string{"src/a.go", "src/b.go", "./src/a.go", " src/**/*.go ", "with space.go", "../outside.go"}
	rng := rand.New(rand.NewPCG(3, 7))
	blocked, refused, released := 0, 0, 0
	for range 200 {
		job := jobs[rng.IntN(len(jobs))]
		before := byRow.held(t)
		var rowErr, toolErr error
		if rng.IntN(3) > 0 {
			asked := make([]string, 1+rng.IntN(3))
			requests := make([]recordrelations.WriteRequest, len(asked))
			for i := range asked {
				asked[i] = paths[rng.IntN(len(paths))]
				requests[i] = reserveRow(asked[i])
			}
			var tool *call.ReservationResult
			tool, toolErr = byTool.calls.Reserve(t.Context(), "sess-a", asked, job)
			var rows []recordcommits.RowResult
			rows, rowErr = byRow.commit(t, job, requests...)
			if toolErr == nil && rowErr == nil {
				var got call.ReservationResult
				for _, row := range rows {
					if row.Outcome == "blocked" {
						got.Blocked = append(got.Blocked, row.RowID)
					} else {
						got.Reserved = append(got.Reserved, row.RowID)
					}
				}
				if !slices.Equal(got.Blocked, tool.Blocked) || !slices.Equal(got.Reserved, tool.Reserved) {
					t.Fatalf("%s asked for %q: rows %+v, tool %+v", job, asked, got, *tool)
				}
				blocked += len(got.Blocked)
			}
		} else if len(before) > 0 {
			row := before[rng.IntN(len(before))]
			_, rowErr = byRow.commit(t, job, releaseRow(row.Path, row.Agent))
			if row.Agent != job {
				var invalid *recordrelations.RequestInvalidError
				if !errors.As(rowErr, &invalid) || invalid.Reason != string(recordrelations.ReasonNotOwnWorker) {
					t.Fatalf("%s released %+v: %v", job, row, rowErr)
				}
				rowErr = nil
			} else {
				toolErr = byTool.calls.Release(t.Context(), "sess-a", []string{row.Path}, job)
				released++
			}
		}
		if (toolErr == nil) != (rowErr == nil) {
			t.Fatalf("%s: tool %v, row %v", job, toolErr, rowErr)
		}
		if toolErr != nil {
			refused++
			var invalid *recordrelations.RequestInvalidError
			if !errors.Is(toolErr, call.ErrPathEscape) || !errors.As(rowErr, &invalid) || invalid.Reason != call.ErrPathEscape.Error() {
				t.Fatalf("%s: tool refused with %v, row with %v", job, toolErr, rowErr)
			}
		}
		after := byRow.held(t)
		if tool := byTool.held(t); !slices.Equal(after, tool) {
			t.Fatalf("rows hold %v, tool holds %v", after, tool)
		}
		others := func(held []call.ActiveReservation) []call.ActiveReservation {
			return slices.DeleteFunc(slices.Clone(held), func(r call.ActiveReservation) bool { return r.Agent == job })
		}
		if !slices.Equal(others(before), others(after)) {
			t.Fatalf("%s changed other jobs: %v became %v", job, before, after)
		}
	}
	if blocked < 5 || refused < 5 || released < 5 {
		t.Fatalf("generated %d blocked, %d refused and %d released", blocked, refused, released)
	}
	for _, job := range jobs {
		for _, b := range []*reservationBench{byTool, byRow} {
			// What a merge runs for the job it lands.
			testutil.FailErr(t, "release at merge", db.New(b.db).DeleteAgentCallReservations(t.Context(), db.DeleteAgentCallReservationsParams{SessionID: db.NullString("sess-a"), Agent: job}))
		}
		if tool, rows := byTool.held(t), byRow.held(t); !slices.Equal(tool, rows) {
			t.Fatalf("after %s merged rows hold %v, tool holds %v", job, rows, tool)
		}
	}
}

// A blocked path changes nothing and leaves the commit's other rows applied.
// Only what changed is shown.
func TestBlockedPathAnswersItsRow(t *testing.T) {
	b := newReservationBench(t)
	_, err := b.commit(t, "job-a", reserveRow("src/a.go"))
	testutil.FailErr(t, "reserve", err)
	rows, err := b.commit(t, "job-b", reserveRow("src/b.go"), reserveRow("src/a.go"), reserveRow("src/b.go"))
	testutil.FailErr(t, "reserve with a held path", err)
	type answer struct {
		path, outcome string
		changed       bool
	}
	var got []answer
	for _, row := range rows {
		if row.JobID != "job-b" {
			t.Errorf("row %+v is not of the job that wrote it", row)
		}
		got = append(got, answer{row.RowID, row.Outcome, row.Changed})
	}
	if want := []answer{{"src/b.go", "reserved", true}, {"src/a.go", "blocked", false}, {"src/b.go", "reserved", false}}; !slices.Equal(got, want) {
		t.Errorf("answers %+v, want %+v", got, want)
	}
	if held, want := b.held(t), []call.ActiveReservation{{Path: "src/a.go", Agent: "job-a"}, {Path: "src/b.go", Agent: "job-b"}}; !slices.Equal(held, want) {
		t.Errorf("held %v, want %v", held, want)
	}
	_, err = b.commit(t, "job-b", releaseRow("src/b.go", "job-b"))
	testutil.FailErr(t, "release", err)
	if want := []string{"sess-b reserved root:src/a.go", "sess-b reserved root:src/b.go", "sess-b released root:src/b.go"}; !slices.Equal(b.shown, want) {
		t.Errorf("shown %q, want %q", b.shown, want)
	}
}

// Whatever ends a commit or a tool call early leaves no part of it reserved.
func TestReservationsAreWholeOrNothing(t *testing.T) {
	b := newReservationBench(t)
	_, err := b.calls.Reserve(t.Context(), "sess-a", []string{"src/a.go", "../outside.go"}, "job-a")
	if !errors.Is(err, call.ErrPathEscape) {
		t.Fatalf("reserve outside the project: %v", err)
	}
	prepared, err := b.preparers("job-a")[reservationService].Prepare(t.Context(), recordcommits.Commit{}, []recordrelations.WriteRequest{reserveRow("src/a.go")})
	testutil.FailErr(t, "prepare", err)
	request := reserveRow("src/a.go")
	request.Prepared = prepared[0]
	tx, err := b.db.BeginTx(t.Context(), nil)
	testutil.FailErr(t, "begin", err)
	rows, err := b.rows.Apply(t.Context(), tx, recordcommits.Commit{}, []recordrelations.WriteRequest{request})
	testutil.FailErr(t, "roll back", tx.Rollback())
	testutil.FailErr(t, "apply", err)
	if len(rows) != 1 || !rows[0].Changed {
		t.Fatalf("applied %+v", rows)
	}
	if held := b.held(t); len(held) != 0 || len(b.shown) != 0 {
		t.Fatalf("left %v reserved and %q shown", held, b.shown)
	}
}

// A request without a readable prepared value names no job, so it is not applied.
func TestReservationNeedsItsPreparedJob(t *testing.T) {
	b := newReservationBench(t)
	for _, prepared := range []string{"", "{", "{}", `{"path":"a.go","job_id":"job-a","session_id":"sess-a","project_dir":"/tmp/a","later":1}`} {
		r := reserveRow("a.go")
		r.Prepared = []byte(prepared)
		if err := b.rows.Validate(t.Context(), nil, recordcommits.Commit{}, recordcommits.Owed{}, []recordrelations.WriteRequest{r}); !errors.Is(err, recordcommits.ErrPreparedUnreadable) {
			t.Errorf("prepared %q: %v", prepared, err)
		}
	}
}
