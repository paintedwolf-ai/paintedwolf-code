package db

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync/atomic"

	"github.com/lycaon/lycaon/internal/descriptors"
	"modernc.org/sqlite"
)

// SettledText names the columns to screen once a row has ended: one of its
// Settled times is set and it is in no Open state.
type SettledText struct {
	Table, Session string
	Settled        []string
	Open           map[string]string
	Text, JSON     []string
}

// Ended is the condition for a row that has ended. row is empty or a prefix.
func (t SettledText) Ended(row string) string {
	set := make([]string, len(t.Settled))
	for i, column := range t.Settled {
		set[i] = row + `"` + column + `" IS NOT NULL`
	}
	ended := "(" + strings.Join(set, " OR ") + ")"
	for column, state := range t.Open {
		ended += ` AND ` + row + `"` + column + `" IS NOT '` + state + `'`
	}
	return ended
}

// TextScreen prepares the screening of one row of a session. It runs inside a
// write, so it must not wait for the writer.
type TextScreen func(projectID, sessionID string) func(value string, isJSON bool) string

// ScreenSettledText screens rows in the statement that ends them, and in later
// ones that write their text. The rule is on the writer connection, so no
// statement passes it by.
func (s *Store) ScreenSettledText(ctx context.Context, tables []SettledText, screen TextScreen) error {
	s.settled.screen.Store(&screen)
	triggers := settledTriggers(tables)
	s.settled.triggers.Store(&triggers)
	_, err := s.writer.ExecContext(ctx, triggers)
	return err
}

// settledRule is what the writer connection applies, also after a reconnect.
type settledRule struct {
	screen   atomic.Pointer[TextScreen]
	triggers atomic.Pointer[string]
	// row screens the row the running trigger is at. The writer is one
	// connection, which runs one trigger at a time.
	row func(value string, isJSON bool) string
}

const (
	settledRowFunction  = "settled_row"
	settledTextFunction = "settled_text"
)

func settledTriggers(tables []SettledText) string {
	var out strings.Builder
	for _, t := range tables {
		var set []string
		for kind, columns := range [][]string{t.Text, t.JSON} {
			for _, column := range columns {
				set = append(set, fmt.Sprintf(`"%[1]s" = %[2]s(%[3]d, "%[1]s")`, column, settledTextFunction, kind))
			}
		}
		watched := slices.Concat(t.Settled, slices.Collect(maps.Keys(t.Open)), t.Text, t.JSON)
		for _, event := range []string{"INSERT", `UPDATE OF "` + strings.Join(watched, `", "`) + `"`} {
			fmt.Fprintf(&out, `CREATE TEMP TRIGGER IF NOT EXISTS "settled_%[1]s_%[2]s" AFTER %[3]s ON main."%[1]s"
WHEN %[4]s AND NEW."%[5]s" IS NOT NULL
BEGIN
	SELECT %[6]s((SELECT project_id FROM sessions WHERE id = NEW."%[5]s"), NEW."%[5]s");
	UPDATE "%[1]s" SET %[7]s WHERE rowid = NEW.rowid;
END;
`, t.Table, event[:6], event, t.Ended("NEW."), t.Session, settledRowFunction, strings.Join(set, ", "))
		}
	}
	return out.String()
}

// open opens the writer with a driver of its own, which holds the functions.
func (r *settledRule) open(dsn string, observe CommitObserver) (*sql.DB, error) {
	own := &sqlite.Driver{}
	if err := errors.Join(own.RegisterScalarFunction(settledRowFunction, 2, r.prepare),
		own.RegisterScalarFunction(settledTextFunction, 2, r.value)); err != nil {
		return nil, err
	}
	inner := boundedConnector{driverConnector{own, dsn}, descriptors.Primary}
	return sql.OpenDB(workConnector{inner: inner, observe: observe, settled: r}), nil
}

func (r *settledRule) prepare(_ *sqlite.FunctionContext, args []driver.Value) (driver.Value, error) {
	project, _ := args[0].(string)
	session, _ := args[1].(string)
	r.row = (*r.screen.Load())(project, session)
	return nil, nil
}

func (r *settledRule) value(_ *sqlite.FunctionContext, args []driver.Value) (driver.Value, error) {
	kind, _ := args[0].(int64)
	value, _ := args[1].(string)
	if value == "" {
		return args[1], nil
	}
	return r.row(value, kind == 1), nil
}

func (r *settledRule) connected(ctx context.Context, conn sqliteConn) error {
	if r == nil || r.triggers.Load() == nil {
		return nil
	}
	_, err := conn.ExecContext(ctx, *r.triggers.Load(), nil)
	return err
}

type driverConnector struct {
	driver *sqlite.Driver
	dsn    string
}

func (c driverConnector) Connect(context.Context) (driver.Conn, error) { return c.driver.Open(c.dsn) }
func (c driverConnector) Driver() driver.Driver                        { return c.driver }
