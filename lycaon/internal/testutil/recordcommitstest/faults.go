package recordcommitstest

import (
	"context"
	"database/sql/driver"
	"errors"
	"sync"
)

// Fault is what happens at one durable step.
type Fault int

const (
	NoFault Fault = iota
	// CrashBefore stops the host before the step, CrashAfter just after it.
	// Every later operation fails until the bench is reopened.
	CrashBefore
	CrashAfter
	// FailBefore refuses the step and lets the host go on.
	FailBefore
	// LoseAnswer takes the step and reports a failure.
	LoseAnswer
	// LoseAnswerAndRead does the same and also fails the next read.
	LoseAnswerAndRead
)

// AllFaults are the faults a step can meet.
func AllFaults() []Fault {
	return []Fault{CrashBefore, CrashAfter, FailBefore, LoseAnswer, LoseAnswerAndRead}
}

func (f Fault) String() string {
	return [...]string{"none", "crash before", "crash after", "fail before", "lose answer", "lose answer and read"}[f]
}

// Crashes reports whether the host stops at the fault.
func (f Fault) Crashes() bool { return f == CrashBefore || f == CrashAfter }

var (
	// ErrCrashed is what every operation meets after a crash.
	ErrCrashed = errors.New("host stopped")
	// ErrStep is the failure a live host sees.
	ErrStep = errors.New("step failed")
)

// Faults counts durable steps, on the main database and on roots alike, and
// injects one fault at one of them.
type Faults struct {
	// OnRollback runs after each transaction the host gave up. Set it before the
	// database is used.
	OnRollback func()

	mu       sync.Mutex
	at       int
	fault    Fault
	steps    int
	crashed  bool
	failRead bool
}

// Arm restarts the count and places fault at the numbered step, from 1.
func (f *Faults) Arm(at int, fault Fault) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.at, f.fault, f.steps, f.crashed, f.failRead = at, fault, 0, false, false
}

// Steps returns how many durable steps ran since Arm.
func (f *Faults) Steps() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.steps
}

// Step runs one durable step under the armed fault. A step that already failed
// for its own reason keeps its own error.
func (f *Faults) Step(do func() error) error {
	f.mu.Lock()
	if f.crashed {
		f.mu.Unlock()
		return ErrCrashed
	}
	f.steps++
	fault := NoFault
	if f.steps == f.at {
		fault = f.fault
	}
	if fault == CrashBefore || fault == FailBefore {
		defer f.mu.Unlock()
		if f.crashed = fault == CrashBefore; f.crashed {
			return ErrCrashed
		}
		return ErrStep
	}
	f.mu.Unlock()
	err := do()
	if err != nil || fault == NoFault {
		return err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if fault == CrashAfter {
		f.crashed = true
		return ErrCrashed
	}
	f.failRead = fault == LoseAnswerAndRead
	return ErrStep
}

func (f *Faults) alive(read bool) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.crashed {
		return ErrCrashed
	}
	if read && f.failRead {
		f.failRead = false
		return ErrStep
	}
	return nil
}

type connector struct {
	driver.Connector
	faults *Faults
}

func (c connector) Connect(ctx context.Context) (driver.Conn, error) {
	raw, err := c.Connector.Connect(ctx)
	if err != nil {
		return nil, err
	}
	inner, ok := raw.(engineConn)
	if !ok {
		return nil, errors.Join(errors.New("unsupported SQLite connection"), raw.Close())
	}
	return &conn{engineConn: inner, faults: c.faults}, nil
}

type engineConn interface {
	driver.Conn
	driver.ConnBeginTx
	driver.ConnPrepareContext
	driver.ExecerContext
	driver.QueryerContext
}

type conn struct {
	engineConn
	faults *Faults
	inTx   bool
}

func (c *conn) BeginTx(ctx context.Context, opts driver.TxOptions) (driver.Tx, error) {
	if err := c.faults.alive(false); err != nil {
		return nil, err
	}
	tx, err := c.engineConn.BeginTx(ctx, opts)
	if err != nil {
		return nil, err
	}
	c.inTx = true
	return &transaction{Tx: tx, conn: c}, nil
}

func (c *conn) ExecContext(ctx context.Context, query string, args []driver.NamedValue) (result driver.Result, err error) {
	run := func() error {
		result, err = c.engineConn.ExecContext(ctx, query, args)
		return err
	}
	if c.inTx {
		if err := c.faults.alive(false); err != nil {
			return nil, err
		}
		err = run()
		return result, err
	}
	err = c.faults.Step(run)
	return result, err
}

func (c *conn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	if err := c.faults.alive(!c.inTx); err != nil {
		return nil, err
	}
	return c.engineConn.QueryContext(ctx, query, args)
}

type transaction struct {
	driver.Tx
	conn *conn
}

func (t *transaction) Commit() error {
	t.conn.inTx = false
	done := false
	err := t.conn.faults.Step(func() error {
		done = true
		return t.Tx.Commit()
	})
	if !done {
		err = errors.Join(err, t.Tx.Rollback())
	}
	return err
}

func (t *transaction) Rollback() error {
	t.conn.inTx = false
	err := t.Tx.Rollback()
	if t.conn.faults.OnRollback != nil {
		t.conn.faults.OnRollback()
	}
	return err
}
