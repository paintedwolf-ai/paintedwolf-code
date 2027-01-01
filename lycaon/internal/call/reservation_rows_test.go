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
	b.calls = call.NewSQLManager(b.db)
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

// Rows leave the holds that a worker's file writes leave, answer blocked for the
// same paths and refuse the same requests. A job changes only its own, and a
// merge releases them alike.
func TestReservationRowsMatchTheHoldsOfWrites(t *testing.T) {
	byWrite, byRow := newReservationBench(t), newReservationBench(t)
	jobs := []string{"job-a", "job-b", "job-c"}
	paths := []string{"src/a.go", "src/b.go", "./src/a.go", " src/**/*.go ", "with space.go", "../outside.go"}
	rng := rand.New(rand.NewPCG(3, 7))
	blocked, refused, released := 0, 0, 0
	for range 200 {
		job := jobs[rng.IntN(len(jobs))]
		before := byRow.held(t)
		var rowErr, writeErr error
		if rng.IntN(3) > 0 {
			asked := make([]string, 1+rng.IntN(3))
			requests := make([]recordrelations.WriteRequest, len(asked))
			for i := range asked {
				asked[i] = paths[rng.IntN(len(paths))]
				requests[i] = reserveRow(asked[i])
			}
			var write *call.ReservationResult
			write, writeErr = byWrite.calls.Reserve(t.Context(), "sess-a", asked, job)
			var rows []recordcommits.RowResult
			rows, rowErr = byRow.commit(t, job, requests...)
			if writeErr == nil && rowErr == nil {
				var got call.ReservationResult
				for _, row := range rows {
					if row.Outcome == "blocked" {
						got.Blocked = append(got.Blocked, row.RowID)
					} else {
						got.Reserved = append(got.Reserved, row.RowID)
					}
				}
				if !slices.Equal(got.Blocked, write.Blocked) || !slices.Equal(got.Reserved, write.Reserved) {
					t.Fatalf("%s asked for %q: rows %+v, write %+v", job, asked, got, *write)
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
				_, writeErr = byWrite.commit(t, job, releaseRow(row.Path, job))
				released++
			}
		}
		if (writeErr == nil) != (rowErr == nil) {
			t.Fatalf("%s: write %v, row %v", job, writeErr, rowErr)
		}
		if writeErr != nil {
			refused++
			var invalid *recordrelations.RequestInvalidError
			if !errors.Is(writeErr, call.ErrPathEscape) || !errors.As(rowErr, &invalid) || invalid.Reason != string(recordrelations.ReasonPathOutsideFolders) {
				t.Fatalf("%s: write refused with %v, row with %v", job, writeErr, rowErr)
			}
		}
		after := byRow.held(t)
		if held := byWrite.held(t); !slices.Equal(after, held) {
			t.Fatalf("rows hold %v, writes hold %v", after, held)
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
		for _, b := range []*reservationBench{byWrite, byRow} {
			// What a merge runs for the job it lands.
			testutil.FailErr(t, "release at merge", db.New(b.db).DeleteAgentCallReservations(t.Context(), db.DeleteAgentCallReservationsParams{SessionID: db.NullString("sess-a"), Agent: job}))
		}
		if writes, rows := byWrite.held(t), byRow.held(t); !slices.Equal(writes, rows) {
			t.Fatalf("after %s merged rows hold %v, writes hold %v", job, rows, writes)
		}
	}
}

// A blocked path changes nothing and leaves the commit's other rows applied.
// Only what changed is shown.
func TestBlockedPathAnswersItsRow(t *testing.T) {
	b := newReservationBench(t)
	_, err := b.commit(t, "job-a", reserveRow("src/a.go"))
	testutil.FailErr(t, "reserve", err)
	rows, err := b.commit(t, "job-b", reserveRow("src/b.go"), reserveRow("src/a.go"), reserveRow("src/b.go"), reserveRow("src"), reserveRow("src/a.go/part"))
	testutil.FailErr(t, "reserve with a held path", err)
	type answer struct {
		path, outcome, other string
		changed              bool
	}
	var got []answer
	for _, row := range rows {
		if row.JobID != "job-b" {
			t.Errorf("row %+v is not of the job that wrote it", row)
		}
		got = append(got, answer{row.RowID, row.Outcome, row.Other, row.Changed})
	}
	if want := []answer{
		{"src/b.go", "reserved", "", true}, {"src/a.go", "blocked", "", false}, {"src/b.go", "reserved", "", false},
		{"src", "blocked_nested", "src/a.go", false}, {"src/a.go/part", "blocked_nested", "src/a.go", false},
	}; !slices.Equal(got, want) {
		t.Errorf("answers %+v, want %+v", got, want)
	}
	if held, want := b.held(t), []call.ActiveReservation{{RootID: "root", Path: "src/a.go", Agent: "job-a"}, {RootID: "root", Path: "src/b.go", Agent: "job-b"}}; !slices.Equal(held, want) {
		t.Errorf("held %v, want %v", held, want)
	}
	_, err = b.commit(t, "job-b", releaseRow("src/b.go", "job-b"))
	testutil.FailErr(t, "release", err)
	if want := []string{"sess-b reserved root:src/a.go", "sess-b reserved root:src/b.go", "sess-b released root:src/b.go"}; !slices.Equal(b.shown, want) {
		t.Errorf("shown %q, want %q", b.shown, want)
	}
}

// Whatever ends a commit or a write early leaves no part of it reserved.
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
	for _, prepared := range []string{"", "{", "{}", `{"path":"a.go","job_id":"job-a","session_id":"sess-a","root_id":"root","rel":"a.go","later":1}`} {
		r := reserveRow("a.go")
		r.Prepared = []byte(prepared)
		if err := b.rows.Validate(t.Context(), nil, recordcommits.Commit{}, recordcommits.Owed{}, []recordrelations.WriteRequest{r}); !errors.Is(err, recordcommits.ErrPreparedUnreadable) {
			t.Errorf("prepared %q: %v", prepared, err)
		}
	}
}

func TestReservationsAreIdempotentAndPreserveSpaces(t *testing.T) {
	m := call.NewSQLManager(openCallTestDB(t))
	reserve := func(raw string) (string, error) {
		result, err := m.Reserve(t.Context(), "sess-a", []string{raw}, "agent")
		if err != nil {
			return "", err
		}
		if len(result.Reserved) != 1 {
			t.Fatalf("reserve %q: %+v", raw, result)
		}
		return result.Reserved[0], nil
	}
	valid := []struct {
		raw  string
		want string
	}{
		{"./ foo.go", " foo.go"},
		{" foo.go", " foo.go"},
		{"trailing .go ", "trailing .go "},
		{"a/ b.go", "a/ b.go"},
		{"a//b.go", "a/b.go"},
		{"a/../b.go", "b.go"},
		{"./src/main.go", "src/main.go"},
	}
	for _, tc := range valid {
		got, err := reserve(tc.raw)
		if err != nil {
			t.Fatalf("reserve(%q) unexpected error: %v", tc.raw, err)
		}
		if got != tc.want {
			t.Errorf("reserve(%q) = %q, want %q", tc.raw, got, tc.want)
		}
		again, err := reserve(got)
		if err != nil || again != got {
			t.Errorf("reserve(%q) not idempotent: got %q err %v", got, again, err)
		}
	}
	for _, invalid := range []string{"", ".", "../escape.go", "/abs/path.go"} {
		if got, err := reserve(invalid); err == nil {
			t.Errorf("reserve(%q) = %q, want error", invalid, got)
		}
	}

	// Reserve with "./ foo.go", read the shown normalized name (" foo.go"),
	// release by that exact name, and verify another worker can now reserve it.
	b := newReservationBench(t)
	rows, err := b.commit(t, "job-a", reserveRow("./ foo.go"))
	testutil.FailErr(t, "reserve ./ foo.go", err)
	if len(rows) != 1 || rows[0].RowID != " foo.go" || rows[0].Outcome != "reserved_normalized" {
		t.Fatalf("reserve rows = %+v, want RowID=%q Outcome=reserved_normalized", rows, " foo.go")
	}
	shownName := rows[0].RowID

	relRows, err := b.commit(t, "job-a", releaseRow(shownName, "job-a"))
	testutil.FailErr(t, "release by shown name", err)
	if len(relRows) != 1 || !relRows[0].Changed {
		t.Fatalf("release rows = %+v, want Changed=true", relRows)
	}
	if held := b.held(t); len(held) != 0 {
		t.Fatalf("expected 0 active holds after release, got %+v", held)
	}
	bRows, err := b.commit(t, "job-b", reserveRow(shownName))
	testutil.FailErr(t, "job-b reserve", err)
	if len(bRows) != 1 || bRows[0].Outcome != "reserved" {
		t.Fatalf("job-b reserve rows = %+v, want Outcome=reserved", bRows)
	}
}
