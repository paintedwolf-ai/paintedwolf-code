package shell

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/sourcegraph/relation"
	"github.com/lycaon/lycaon/internal/testutil"
)

// strikingBroker answers one chosen broker or lease call with a decided error.
type strikingBroker struct {
	Broker
	at, calls int
	cause     error
	struck    string
}

func (b *strikingBroker) strike(call string) error {
	b.calls++
	if b.calls != b.at {
		return nil
	}
	b.struck = call
	return b.cause
}

type strikingSource struct {
	relation.Source
	broker *strikingBroker
}

func (s strikingSource) Load(ctx context.Context, names []string) (relation.Snapshot, error) {
	if err := s.broker.strike("load"); err != nil {
		return relation.Snapshot{}, err
	}
	return s.Source.Load(ctx, names)
}

func (b *strikingBroker) Open(ctx context.Context, operand string, readonly bool) (*Lease, error) {
	if err := b.strike("open"); err != nil {
		return nil, err
	}
	l, err := b.Broker.Open(ctx, operand, readonly)
	if err != nil {
		return nil, err
	}
	inner := *l
	l.Source = strikingSource{inner.Source, b}
	l.Validate = func(ctx context.Context) error {
		if err := b.strike("validate"); err != nil {
			return err
		}
		return inner.Validate(ctx)
	}
	l.Authorize = func(ctx context.Context, id string) error {
		if err := b.strike("authorize"); err != nil {
			return err
		}
		return inner.Authorize(ctx, id)
	}
	l.Acquire = func(ctx context.Context) (func(), error) {
		if err := b.strike("acquire"); err != nil {
			return nil, err
		}
		return inner.Acquire(ctx)
	}
	l.Publish = func(ctx context.Context, n int64, commit func() error) error {
		if err := b.strike("publish"); err != nil {
			return err
		}
		return inner.Publish(ctx, n, commit)
	}
	return l, nil
}

func admitAll(context.Context, Write) error { return nil }

// What the broker decided is what the caller learns, whichever call decided it
// and whatever the caller was doing. Nothing on the way gives a changed
// assignment, a busy database or a failed read another meaning.
func TestBrokerDecisionsSurviveEveryRoute(t *testing.T) {
	const peer = "/db/peer.db"
	run := func(script string) func(context.Context, Invocation) error {
		return func(ctx context.Context, in Invocation) error {
			in.Args, in.Stdin = []string{mainPath}, strings.NewReader(script)
			_, err := Run(ctx, in)
			return err
		}
	}
	routes := map[string]func(context.Context, Invocation) error{
		"query":     run("SELECT * FROM calls; SELECT * FROM kept;"),
		"write":     run("INSERT INTO kept VALUES(2); BEGIN; UPDATE kept SET i=3; COMMIT;"),
		"schema":    run("CREATE VIEW seen AS SELECT * FROM calls; SELECT * FROM seen; DROP VIEW seen;"),
		"temporary": run("CREATE TEMP TABLE held AS SELECT * FROM kept; SELECT * FROM held;"),
		"attach":    run("ATTACH '" + peer + "' AS peer; SELECT * FROM peer.facts; DETACH peer;"),
		"metadata":  run(".tables\n.schema\n.indexes\nPRAGMA table_info(kept);"),
		"reader": func(ctx context.Context, in Invocation) error {
			in.Args = []string{mainPath}
			r, err := OpenReader(ctx, in)
			if err != nil {
				return err
			}
			defer func() { _ = r.Close() }()
			for _, sql := range []string{"ATTACH DATABASE '" + peer + "' AS peer", "SELECT * FROM peer.facts", "SELECT * FROM calls"} {
				c, err := r.Execute(sql, Parameters{})
				if err != nil {
					return err
				}
				for {
					row, err := c.Next()
					if err != nil {
						return err
					}
					if row == nil {
						break
					}
				}
				if err := c.Close(); err != nil {
					return err
				}
			}
			return nil
		},
		"tables": func(ctx context.Context, in Invocation) error {
			in.Args = []string{mainPath}
			_, _, err := Tables(ctx, in)
			return err
		},
		"receipt": func(ctx context.Context, in Invocation) error {
			in.Args = []string{mainPath}
			_, err := Receipt(ctx, in)
			return err
		},
	}
	for name, route := range routes {
		for _, kind := range []ErrorKind{Stale, UnknownObject, Interrupted, BudgetExceeded, "busy", "unreadable"} {
			for at := 1; ; at++ {
				h := graphHost(t)
				seed := func(path, sql string) {
					t.Helper()
					_, err := Run(t.Context(), Invocation{Args: []string{path, sql}, Broker: h, Budget: h, OperationID: path, AdmitWrite: admitAll})
					testutil.FailErr(t, "seed", err)
				}
				seed(mainPath, "CREATE TABLE kept(i); INSERT INTO kept VALUES(1)")
				seed(peer, "CREATE TABLE facts(i); INSERT INTO facts VALUES(1)")
				cause := classify(kind, errors.New("decided by the broker"))
				if kind == Interrupted {
					cause = fmt.Errorf("read binding: %w", context.Canceled)
				}
				b := &strikingBroker{Broker: h, at: at, cause: cause}
				err := route(t.Context(), Invocation{Broker: b, Budget: h, OperationID: "route", AdmitWrite: admitAll})
				if b.struck == "" {
					if err != nil {
						t.Errorf("%s: %v", name, err)
					}
					if at == 1 {
						t.Errorf("%s never asked the broker", name)
					}
					break
				}
				if err == nil {
					t.Errorf("%s: %s %d answered %s and was ignored", name, b.struck, at, kind)
				} else if got := Kind(err); got != kind {
					t.Errorf("%s: %s %d answered %s, the caller learned %s (%v)", name, b.struck, at, kind, got, err)
				}
			}
		}
	}
}

// A stop during or after any commit names the first statement whose effect is
// not saved, or the last one that is.
func TestResumeFollowsTheCommitThatFailed(t *testing.T) {
	const script = "INSERT INTO kept VALUES(1);\nBEGIN;\nINSERT INTO kept VALUES(2);\nCOMMIT;\nINSERT INTO kept VALUES(3);"
	units := []struct{ open, commit string }{{"INSERT INTO kept VALUES(1)", "INSERT INTO kept VALUES(1)"}, {"BEGIN", "COMMIT"}, {"INSERT INTO kept VALUES(3)", "INSERT INTO kept VALUES(3)"}}
	for unit, want := range units {
		for _, after := range []bool{false, true} {
			h := graphHost(t)
			_, err := Run(t.Context(), Invocation{Args: []string{mainPath, "CREATE TABLE kept(i)"}, Broker: h, Budget: h, OperationID: "seed", AdmitWrite: admitAll})
			testutil.FailErr(t, "seed", err)
			b := &publishFault{Broker: h, at: unit + 1, after: after}
			res, err := Run(t.Context(), Invocation{Args: []string{mainPath}, Stdin: strings.NewReader(script), Broker: b, Budget: h, OperationID: "run", AdmitWrite: admitAll})
			var stop *StatementError
			if !errors.As(err, &stop) {
				t.Fatalf("unit %d after=%t: %v", unit, after, err)
			}
			saved, text := unit, want.open
			if after {
				saved, text = unit+1, want.commit
			}
			first := unit == 0 && !after
			if len(res.Commits) != saved || (stop.Resume == nil) != first || !first && (stop.Resume.Text != text || stop.Resume.Saved != after) {
				t.Errorf("unit %d after=%t: %d commits, resume %+v", unit, after, len(res.Commits), stop.Resume)
			}
		}
	}
}

// publishFault fails one publication before or after its commit.
type publishFault struct {
	Broker
	at, calls int
	after     bool
}

func (b *publishFault) Open(ctx context.Context, operand string, readonly bool) (*Lease, error) {
	l, err := b.Broker.Open(ctx, operand, readonly)
	if err != nil {
		return nil, err
	}
	publish := l.Publish
	l.Publish = func(ctx context.Context, n int64, commit func() error) error {
		b.calls++
		failed := errors.New("publication failed")
		if b.calls != b.at {
			return publish(ctx, n, commit)
		}
		if !b.after {
			return failed
		}
		return errors.Join(publish(ctx, n, commit), failed)
	}
	return l, nil
}
