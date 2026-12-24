package db

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"fmt"
	"strings"
	"sync/atomic"

	"github.com/lycaon/lycaon/internal/descriptors"
	"modernc.org/sqlite"
)

// SettledText names the columns to screen when a row's Settled time is set.
type SettledText struct {
	Table, Session, Settled string
	Text, JSON              []string
}

// TextScreen masks one value of a session. It runs inside the settling write,
// so it must not wait for the writer.
type TextScreen func(projectID, sessionID, value string, isJSON bool) string

// ScreenSettledText screens rows in the statement that settles them. The rule is
// on the writer connection, so no settling statement passes it by.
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
}

const settledTextFunction = "screen_settled_text"

func settledTriggers(tables []SettledText) string {
	var out strings.Builder
	for _, t := range tables {
		var set []string
		for kind, columns := range [][]string{t.Text, t.JSON} {
			for _, column := range columns {
				set = append(set, fmt.Sprintf(`"%[1]s" = %[2]s((SELECT project_id FROM sessions WHERE id = NEW."%[3]s"), NEW."%[3]s", %[4]d, "%[1]s")`,
					column, settledTextFunction, t.Session, kind))
			}
		}
		for event, when := range map[string]string{"INSERT": "INSERT", "UPDATE": `UPDATE OF "` + t.Settled + `"`} {
			fmt.Fprintf(&out, `CREATE TEMP TRIGGER IF NOT EXISTS "settled_%[1]s_%[2]s" AFTER %[3]s ON main."%[1]s"
WHEN NEW."%[4]s" IS NOT NULL AND NEW."%[5]s" IS NOT NULL
BEGIN UPDATE "%[1]s" SET %[6]s WHERE rowid = NEW.rowid; END;
`, t.Table, event, when, t.Settled, t.Session, strings.Join(set, ", "))
		}
	}
	return out.String()
}

// open opens the writer with a driver of its own, which holds the function.
func (r *settledRule) open(dsn string, observe CommitObserver) (*sql.DB, error) {
	own := &sqlite.Driver{}
	if err := own.RegisterScalarFunction(settledTextFunction, 4, r.value); err != nil {
		return nil, err
	}
	inner := boundedConnector{driverConnector{own, dsn}, descriptors.Primary}
	return sql.OpenDB(workConnector{inner: inner, observe: observe, settled: r}), nil
}

func (r *settledRule) value(_ *sqlite.FunctionContext, args []driver.Value) (driver.Value, error) {
	value, _ := args[3].(string)
	screen := r.screen.Load()
	if value == "" || screen == nil {
		return args[3], nil
	}
	project, _ := args[0].(string)
	session, _ := args[1].(string)
	kind, _ := args[2].(int64)
	return (*screen)(project, session, value, kind == 1), nil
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
