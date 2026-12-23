package recordcommits_test

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/recordcommits"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/recordcommitstest"
)

func finding(name string) []recordrelations.WriteRequest {
	return []recordrelations.WriteRequest{{
		Relation: recordrelations.SharedFindings, Service: recordcommitstest.Findings, Op: recordrelations.RequestInsert,
		Columns: []string{"summary"}, Values: map[string]any{"finding_id": name, "summary": name}, ID: name, Settles: recordrelations.SettleCommit,
	}}
}

// scriptedRoot stands in for a root whose writer lease was lost, so that two
// recoverers can both believe they hold it.
type scriptedRoot func(ctx context.Context) (recordcommits.RootVerdict, error)

func (r scriptedRoot) HoldRoot(context.Context, string, string) (recordcommits.HeldRoot, error) {
	return r, nil
}

func (r scriptedRoot) Verdict(ctx context.Context, _ string, _ int64) (recordcommits.RootVerdict, error) {
	return r(ctx)
}

func (scriptedRoot) Release() {}

func prepare(t *testing.T, b *recordcommitstest.Bench, session, operation string) (*recordcommits.Call, *recordcommits.Pending) {
	t.Helper()
	call := b.Store.Begin(session, "call-"+operation, "worker")
	pending, err := call.Prepare(t.Context(), operation, "root", 1, finding(operation))
	testutil.FailErr(t, "prepare "+operation, err)
	return call, pending
}

// An answer older than another recoverer's claim decides nothing.
func TestFenceStopsAnOlderAnswer(t *testing.T) {
	b := recordcommitstest.New(t, "s")
	prepare(t, b, "s", "op")
	olderAsked, newerAsked, olderDone := make(chan struct{}), make(chan struct{}), make(chan error, 1)
	b.Roots = scriptedRoot(func(context.Context) (recordcommits.RootVerdict, error) {
		close(olderAsked)
		<-newerAsked
		return recordcommits.RootUntouched, nil
	})
	older := b.NewStore()
	b.Roots = scriptedRoot(func(context.Context) (recordcommits.RootVerdict, error) {
		close(newerAsked)
		if err := <-olderDone; err != nil {
			t.Errorf("older recoverer: %v", err)
		}
		return recordcommits.RootCommitted, nil
	})
	newer := b.NewStore()
	go func() { olderDone <- older.Recover(context.Background(), "s") }()
	<-olderAsked
	testutil.FailErr(t, "newer recoverer", newer.Recover(t.Context(), "s"))
	if got := b.Effects(recordcommitstest.Findings, "op"); !slices.Equal(got, []string{"op"}) || b.Records("op") != 1 || len(b.Unsettled()) != 0 {
		t.Fatalf("applied %v with %d records, unsettled %v", got, b.Records("op"), b.Unsettled())
	}
}

// A commit waits for an earlier one on the same service in its session. The
// wait ends with a typed refusal that applied nothing, and other sessions never
// wait.
func TestCommitWaitsForAnEarlierOneOnItsService(t *testing.T) {
	b := recordcommitstest.New(t, "s", "other")
	b.After = recordcommitstest.Expired
	b.Open()
	_, pending := prepare(t, b, "s", "first")
	if _, err := b.Store.Begin("s", "second", "worker").Commit(t.Context(), "second", finding("second")); !errors.Is(err, recordcommits.ErrHeld) || b.Records("second") != 0 {
		t.Fatalf("held commit: %v with %d records", err, b.Records("second"))
	}
	_, err := b.Store.Begin("other", "beside", "worker").Commit(t.Context(), "beside", finding("beside"))
	testutil.FailErr(t, "another session", err)
	_, err = pending.Finish(t.Context(), recordcommits.RootCommitted)
	testutil.FailErr(t, "finish", err)

	calls, waiting := 0, make(chan struct{})
	b.After = func(d time.Duration) (<-chan time.Time, func()) {
		if calls++; calls == 2 {
			close(waiting)
		}
		return recordcommitstest.Never(d)
	}
	b.Open()
	_, pending = prepare(t, b, "s", "third")
	done := make(chan error, 1)
	go func() {
		_, err := b.Store.Begin("s", "fourth", "worker").Commit(context.Background(), "fourth", finding("fourth"))
		done <- err
	}()
	<-waiting
	_, err = pending.Finish(t.Context(), recordcommits.RootCommitted)
	testutil.FailErr(t, "finish third", err)
	testutil.FailErr(t, "released commit", <-done)
	if got := b.Effects(recordcommitstest.Findings, ""); !slices.Equal(got, []string{"beside", "first", "third", "fourth"}) {
		t.Fatalf("applied %v", got)
	}
}
