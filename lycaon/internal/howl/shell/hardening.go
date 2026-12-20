package shell

import (
	"context"
	"errors"
	"io"
	"strings"

	"github.com/lycaon/lycaon/internal/howl/hardening"
)

const hardeningRecordsOperand = "/db/records.db"

func init() {
	hardening.RegisterRoute(hardening.Route{
		ID:   hardening.RouteSQLite3,
		Open: openSQLite3HardeningConnection,
	})
	hardening.RegisterRoute(hardening.Route{
		ID:   hardening.RouteSavedView,
		Open: openSavedViewHardeningConnection,
	})
}

// LiveConnection exposes r's managed SQLite connection for F1/F2 hardening checks.
func (r *Reader) LiveConnection(route hardening.RouteID) *hardening.LiveConnection {
	return &hardening.LiveConnection{
		Route:   route,
		RawConn: r.s.store.c,
		Eval: func(_ context.Context, statement string) error {
			r.s.statements = 0
			c, err := r.Execute(statement, Parameters{})
			if err != nil {
				return err
			}
			return c.Close()
		},
		Close: r.Close,
	}
}

type hardeningHost struct{}

func (hardeningHost) Open(_ context.Context, operand string, _ bool) (*Lease, error) {
	if operand != hardeningRecordsOperand {
		return nil, fail(Admission, "unregistered attachment operand")
	}
	ok := func(context.Context, string) error { return nil }
	return &Lease{
		RootID:    "records",
		New:       true,
		Memory:    true,
		ReadOnly:  true,
		Records:   true,
		Authorize: ok,
		Validate:  func(context.Context) error { return nil },
		Close:     func() error { return nil },
	}, nil
}

func (hardeningHost) Guard(_ context.Context, _ []string, fn func() error) error {
	return fn()
}

func (hardeningHost) Reserve(_ context.Context, _ string, _ int64) (func(), error) {
	return func() {}, nil
}

func openSQLite3HardeningConnection(ctx context.Context) (*hardening.LiveConnection, error) {
	in := Invocation{
		Args:        []string{"-readonly", hardeningRecordsOperand},
		Broker:      hardeningHost{},
		Budget:      hardeningHost{},
		OperationID: "hardening-sqlite3",
		Stdout:      io.Discard,
		Stderr:      io.Discard,
	}
	s, err := openWorkspace(ctx, in, hardeningRecordsOperand, true)
	if err != nil {
		return nil, err
	}
	return &hardening.LiveConnection{
		Route:   hardening.RouteSQLite3,
		RawConn: s.store.c,
		Eval: func(evalCtx context.Context, statement string) error {
			s.statements = 0
			return s.script(evalCtx, strings.NewReader(statement))
		},
		Close: func() error { return s.close(context.WithoutCancel(ctx)) },
	}, nil
}

func openSavedViewHardeningConnection(ctx context.Context) (*hardening.LiveConnection, error) {
	r, err := OpenReader(ctx, Invocation{
		Args:        []string{hardeningRecordsOperand},
		Broker:      hardeningHost{},
		Budget:      hardeningHost{},
		OperationID: "hardening-saved-view",
	})
	if err != nil {
		return nil, err
	}
	if r.s == nil || r.s.store.c == nil {
		_ = r.Close()
		return nil, errors.New("saved view reader opened without live connection")
	}
	return r.LiveConnection(hardening.RouteSavedView), nil
}
