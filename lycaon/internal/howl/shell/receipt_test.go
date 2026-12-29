package shell

import (
	"context"
	"errors"
	"testing"
)

type leaseCloseFailure struct{ *testHost }

func (b leaseCloseFailure) Open(ctx context.Context, path string, ro bool) (*Lease, error) {
	l, err := b.testHost.Open(ctx, path, ro)
	if err == nil {
		close := l.Close
		l.Close = func() error { return errors.Join(close(), errors.New("cleanup failed")) }
	}
	return l, err
}

func TestBoundReceiptAfterLeaseFailure(t *testing.T) {
	h := graphHost(t)
	invoke(t, h, "prior", 0, "", "/db/peer.db", "CREATE TABLE pending(x)")
	in := Invocation{Args: []string{mainPath, "ATTACH '/db/peer.db' AS peer;CREATE TABLE q AS SELECT * FROM peer.pending"}, OperationID: "task", Broker: leaseCloseFailure{h}, Budget: h}
	r, err := Run(t.Context(), in)
	if err == nil || len(r.Commits) != 1 {
		t.Fatalf("cleanup after commit %+v %v", r, err)
	}
	in.Broker = h
	replay, err := Run(t.Context(), in)
	if Kind(err) != AlreadyPublished || len(replay.Commits) != 1 || replay.Commits[0] != r.Commits[0] {
		t.Fatal(replay, err)
	}
	h.blocked["rootB"] = true
	if denied, err := Run(t.Context(), in); len(denied.Commits) != 0 || err == nil {
		t.Fatal(denied, err)
	}
}
