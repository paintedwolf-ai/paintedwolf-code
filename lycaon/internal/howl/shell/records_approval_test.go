package shell_test

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/howl/shell"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/testutil"
)

// approvalFixture is a records database whose review records need approval. It
// reports how often a person was asked and whether a statement's time was
// running then.
type approvalFixture struct {
	metered  atomic.Int32
	asked    int
	inTime   bool
	answer   error
	readRuns int
}

func (f *approvalFixture) after(time.Duration) (<-chan time.Time, func()) {
	f.metered.Add(1)
	return nil, func() { f.metered.Add(-1) }
}

func (f *approvalFixture) invocation(asksOn string, args ...string) shell.Invocation {
	readers := &recordrelations.Readers{
		ReviewRuns: func(context.Context, recordrelations.Request) ([]recordrelations.ReviewRunsRow, []recordrelations.Incomplete, error) {
			f.readRuns++
			return []recordrelations.ReviewRunsRow{{RunId: "r1"}}, nil, nil
		},
	}
	reach := func(name string) *recordrelations.Reach {
		r := &recordrelations.Reach{Kinds: recordrelations.AllKinds()}
		if name == asksOn {
			r.AskKinds = map[recordrelations.Kind]bool{recordrelations.ReviewKind: true}
			r.AdmitAsk = func(context.Context, []recordrelations.Kind, []recordrelations.Name) error {
				f.asked++
				f.inTime = f.inTime || f.metered.Load() != 0
				return f.answer
			}
		}
		return r
	}
	return shell.Invocation{
		Args: args,
		Broker: &reachBrokerStub{leases: map[string]*shell.Lease{
			"records.db": newRecordsLease("records", readers, reach("records.db")),
			"peer.db":    newRootLease("root-peer", staticSource{}, nil, reach("peer.db")),
			"root.db":    newRootLease("root", staticSource{}, nil, reach("root.db")),
		}},
		Budget:        unlimitedBudget{},
		DeadlineAfter: f.after,
	}
}

func approvalReason(t *testing.T, err error) string {
	t.Helper()
	denied, ok := shell.RecordsDenied(err)
	if !ok {
		t.Fatalf("err = %v, want a records refusal", err)
	}
	return denied.Reason
}

// A person may take any time to answer, so no statement time runs meanwhile.
func TestRecordsApprovalIsRequestedOutsideStatementTime(t *testing.T) {
	const read = "SELECT run_id FROM review_runs"
	for name, script := range map[string]string{
		"first statement":         read + ";",
		"after an attachment":     "ATTACH 'peer.db' AS p; SELECT 1; " + read + ";",
		"after a needed creation": "CREATE TEMP TABLE t AS SELECT 1 AS x; SELECT run_id FROM review_runs, t;",
		"ahead of a transaction":  "ATTACH 'peer.db' AS p; BEGIN; " + read + "; COMMIT;",
	} {
		for _, stdin := range []bool{false, true} {
			f := &approvalFixture{}
			in := f.invocation("records.db", "records.db")
			if stdin {
				in.Stdin = strings.NewReader(script)
			} else {
				in.Args = append(in.Args, script)
			}
			var out bytes.Buffer
			in.Stdout = &out
			if _, err := shell.Run(t.Context(), in); err != nil {
				t.Fatalf("%s (stdin %t): %v", name, stdin, err)
			}
			if f.asked != 1 || f.inTime || !strings.Contains(out.String(), "r1") {
				t.Errorf("%s (stdin %t): asked %d, inside statement time %t, out %q", name, stdin, f.asked, f.inTime, out.String())
			}
		}
	}

	// Input that arrives while it runs is not known ahead of the attachment.
	f := &approvalFixture{}
	in := f.invocation("records.db", "root.db")
	in.Stdin = strings.NewReader("ATTACH 'records.db' AS r; SELECT run_id FROM r.review_runs;")
	if _, err := shell.Run(t.Context(), in); err != nil || f.asked != 1 || f.inTime {
		t.Errorf("attached records from stdin: err %v, asked %d, inside statement time %t", err, f.asked, f.inTime)
	}
}

// approvalReads are the two ways a guest program runs SQL on its connection.
var approvalReads = map[string]func(*shell.Reader, string) error{
	"execute": func(r *shell.Reader, text string) error {
		cur, err := r.Execute(text, shell.Parameters{})
		if err != nil {
			return err
		}
		return cur.Close()
	},
	"prepared": func(r *shell.Reader, text string) error {
		stmt, err := r.Prepare(text)
		if err != nil {
			return err
		}
		cur, err := stmt.Execute(shell.Parameters{})
		if err != nil {
			return err
		}
		return cur.Close()
	},
}

func TestReaderRecordsApproval(t *testing.T) {
	const read = "SELECT run_id FROM review_runs"
	for name, run := range approvalReads {
		t.Run(name, func(t *testing.T) {
			f := &approvalFixture{answer: errors.New("the request expired")}
			r, err := shell.OpenReader(t.Context(), f.invocation("records.db", "records.db"))
			testutil.FailErr(t, "open reader", err)
			defer func() { testutil.FailErr(t, "close reader", r.Close()) }()

			// An open transaction holds locks, so nothing is asked in it.
			testutil.FailErr(t, "begin", run(r, "BEGIN"))
			if reason := approvalReason(t, run(r, read)); reason != recordrelations.ApprovalInTransaction || f.asked != 0 {
				t.Fatalf("inside a transaction: reason %q, asked %d", reason, f.asked)
			}
			testutil.FailErr(t, "roll back", r.Rollback())

			// No answer is not a refusal: the next read asks again.
			if reason := approvalReason(t, run(r, read)); reason != recordrelations.ApprovalUnanswered || f.asked != 1 {
				t.Fatalf("no answer: reason %q, asked %d", reason, f.asked)
			}
			f.answer = nil
			testutil.FailErr(t, "approved read", run(r, read))
			testutil.FailErr(t, "begin", run(r, "BEGIN"))
			testutil.FailErr(t, "approved read inside a transaction", run(r, read))
			testutil.FailErr(t, "roll back", r.Rollback())
			if f.asked != 2 || f.inTime {
				t.Fatalf("approved: asked %d, inside statement time %t", f.asked, f.inTime)
			}
		})
	}
	t.Run("denied", func(t *testing.T) {
		f := &approvalFixture{answer: recordrelations.ErrAskDenied}
		r, err := shell.OpenReader(t.Context(), f.invocation("records.db", "records.db"))
		testutil.FailErr(t, "open reader", err)
		defer func() { testutil.FailErr(t, "close reader", r.Close()) }()
		for range 2 {
			if reason := approvalReason(t, approvalReads["execute"](r, read)); reason != recordrelations.ApprovalDenied {
				t.Fatalf("denied read reason = %q", reason)
			}
		}
		if f.asked != 1 || f.readRuns != 0 {
			t.Fatalf("denied: asked %d, reads %d", f.asked, f.readRuns)
		}
	})
}
