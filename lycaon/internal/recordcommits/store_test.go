package recordcommits_test

import (
	"context"
	"errors"
	"slices"
	"testing"
	"testing/synctest"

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

func propose(t *testing.T, call *recordcommits.Call, operation string) *recordcommits.Proposal {
	t.Helper()
	p, err := call.Propose(context.Background(), operation, finding(operation), recordcommits.Admission{})
	testutil.FailErr(t, "propose "+operation, err)
	return p
}

func prepare(t *testing.T, b *recordcommitstest.Bench, session, operation string) (*recordcommits.Call, *recordcommits.Pending) {
	t.Helper()
	call := b.Store.Begin(session, "call-"+operation, "worker")
	pending, err := call.Prepare(t.Context(), propose(t, call, operation), "root", 1)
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

// A commit that waited past its deadline is refused and applied nothing, and
// other sessions never wait.
func TestHeldCommitEndsAtItsDeadline(t *testing.T) {
	b := recordcommitstest.New(t, "s", "other")
	b.After = recordcommitstest.Expired
	b.Open()
	_, pending := prepare(t, b, "s", "first")
	second := b.Store.Begin("s", "second", "worker")
	if _, err := second.Commit(t.Context(), propose(t, second, "second")); !errors.Is(err, recordcommits.ErrHeld) || b.Records("second") != 0 {
		t.Fatalf("held commit: %v with %d records", err, b.Records("second"))
	}
	beside := b.Store.Begin("other", "beside", "worker")
	_, err := beside.Commit(t.Context(), propose(t, beside, "beside"))
	testutil.FailErr(t, "another session", err)
	_, err = pending.Finish(t.Context(), recordcommits.RootCommitted)
	testutil.FailErr(t, "finish", err)
	if got := b.Effects(recordcommitstest.Findings, ""); !slices.Equal(got, []string{"beside", "first"}) {
		t.Fatalf("applied %v", got)
	}
}

// Everything that ends a hold wakes the commit that waits for it, also when the
// host never learned that its own write took effect. The deadline never comes
// here, so a missed wake leaves every goroutine of the bubble blocked, which
// ends the test at once.
func TestEndOfAHoldWakesTheWaitingCommit(t *testing.T) {
	finish := func(verdict recordcommits.RootVerdict) func(*recordcommitstest.Bench, *recordcommits.Pending) {
		return func(_ *recordcommitstest.Bench, p *recordcommits.Pending) {
			// The record says what happened, whatever this answer is.
			_, _ = p.Finish(context.Background(), verdict)
		}
	}
	for _, end := range []struct {
		name string
		run  func(*recordcommitstest.Bench, *recordcommits.Pending)
		want []string
	}{
		{"applied", finish(recordcommits.RootCommitted), []string{"held", "waiting"}},
		{"withdrawn", finish(recordcommits.RootUntouched), []string{"waiting"}},
		// The bench has no roots, so recovery sets the record aside.
		{"set aside", func(b *recordcommitstest.Bench, _ *recordcommits.Pending) {
			_ = b.Store.Recover(context.Background(), "s")
		}, []string{"waiting"}},
	} {
		for _, fault := range []recordcommitstest.Fault{recordcommitstest.NoFault, recordcommitstest.LoseAnswer, recordcommitstest.LoseAnswerAndRead} {
			t.Run(end.name+"/"+fault.String(), func(t *testing.T) {
				b := recordcommitstest.New(t, "s")
				b.After = recordcommitstest.Never
				synctest.Test(t, func(t *testing.T) {
					defer b.Close()
					held := make(chan struct{}, 1)
					b.Faults.OnRollback = func() {
						select {
						case held <- struct{}{}:
						default:
						}
					}
					b.Open()
					_, pending := prepare(t, b, "s", "held")
					done := make(chan error, 1)
					call := b.Store.Begin("s", "waiting", "worker")
					prepared := &numbering{}
					waiting, err := call.Propose(context.Background(), "waiting", finding("waiting"), preparedBy(prepared))
					testutil.FailErr(t, "propose", err)
					go func() {
						_, err := call.Commit(context.Background(), waiting)
						done <- err
					}()
					<-held
					b.Faults.Arm(lastStep(end.name), fault)
					end.run(b, pending)
					testutil.FailErr(t, "waiting commit", <-done)
					if prepared.n < 2 {
						t.Error("the waiting commit was applied as it was prepared before the wait")
					}
					if got := b.Effects(recordcommitstest.Findings, ""); !slices.Equal(got, end.want) {
						t.Fatalf("applied %v, want %v", got, end.want)
					}
				})
			})
		}
	}
}

// lastStep is the durable step that ends the hold. Recovery claims the record
// before it sets it aside.
func lastStep(end string) int {
	if end == "set aside" {
		return 2
	}
	return 1
}

type cancelingRoot struct {
	cancel   context.CancelFunc
	held     bool
	released bool
	verdict  recordcommits.RootVerdict
}

func (r *cancelingRoot) HoldRoot(context.Context, string, string) (recordcommits.HeldRoot, error) {
	if r.held {
		return nil, recordcommits.ErrRootBusy
	}
	r.held = true
	if r.cancel != nil {
		cancel := r.cancel
		r.cancel = nil
		cancel()
	}
	return r, nil
}

func (r *cancelingRoot) Verdict(context.Context, string, int64) (recordcommits.RootVerdict, error) {
	return r.verdict, nil
}

func (r *cancelingRoot) Release() {
	r.held = false
	r.released = true
}

// A recovery canceled just as HoldRoot returns its hold still releases the
// write lease, so a later recovery can hold the root and settle the record.
func TestCanceledRecoveryReleasesHeldRoot(t *testing.T) {
	b := recordcommitstest.New(t, "s")
	prepare(t, b, "s", "op")
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	root := &cancelingRoot{cancel: cancel, verdict: recordcommits.RootCommitted}
	b.Roots = root
	store := b.NewStore()
	if err := store.Recover(ctx, "s"); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled recovery: %v, want context.Canceled", err)
	}
	if root.held || !root.released {
		t.Fatalf("after canceled recovery: held=%t released=%t, want released", root.held, root.released)
	}
	testutil.FailErr(t, "subsequent recovery", store.Recover(t.Context(), "s"))
	if got := b.Effects(recordcommitstest.Findings, "op"); !slices.Equal(got, []string{"op"}) || len(b.Unsettled()) != 0 {
		t.Fatalf("applied %v, unsettled %v", got, b.Unsettled())
	}
}
