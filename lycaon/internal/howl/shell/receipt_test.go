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
	in := Invocation{Args: []string{mainPath, "ATTACH '/db/peer.db' AS peer;CREATE TABLE q AS SELECT * FROM peer.pending"}, OperationID: "task", Binding: "reviewed", Broker: leaseCloseFailure{h}, Budget: h, AdmitWrite: func(context.Context, Write) error { return nil }}
	r, err := Run(t.Context(), in)
	if err == nil || len(r.Commits) != 1 {
		t.Fatalf("cleanup after commit %+v %v", r, err)
	}
	in.Args = in.Args[:1]
	in.Broker = h
	got, err := Receipt(t.Context(), in)
	if err != nil || len(got) != 1 || got[0] != r.Commits[0] {
		t.Fatal(got, err)
	}
	if g := got[0].InputGenerations(); len(g) != 2 || g["rootA"] != 0 || g["rootB"] != 1 {
		t.Fatalf("inputs %v", g)
	}
	in.Binding = "other"
	if c, e := Receipt(t.Context(), in); len(c) != 0 || Kind(e) != Stale {
		t.Fatal(c, e)
	}
	in.Binding = "reviewed"
	h.blocked["rootB"] = true
	if c, e := Receipt(t.Context(), in); len(c) != 0 || e == nil {
		t.Fatal(c, e)
	}
}
