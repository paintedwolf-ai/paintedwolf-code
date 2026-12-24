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
// statement passes it by. A row that ends or goes also releases the kept
// findings of a chat that has no other use for them.
func (s *Store) ScreenSettledText(ctx context.Context, tables []SettledText, screen TextScreen) error {
	s.settled.screen.Store(&screen)
	release := releaseFindings(tables)
	s.settled.release.Store(&release)
	triggers := settledTriggers(tables, release)
	s.settled.triggers.Store(&triggers)
	_, err := s.writer.ExecContext(ctx, triggers)
	return err
}

// ReleaseFindings drops the kept findings of every swept chat whose rows have
// all ended.
func (s *Store) ReleaseFindings(ctx context.Context, tx *sql.Tx) error {
	release := s.settled.release.Load()
	if release == nil {
		return nil
	}
	_, err := tx.ExecContext(ctx, *release)
	return err
}

// settledRule is what the writer connection applies, also after a reconnect.
type settledRule struct {
	screen            atomic.Pointer[TextScreen]
	triggers, release atomic.Pointer[string]
	// replaced reports that the open transaction removed text that older pages
	// still hold; truncate asks for their removal.
	replaced bool
	truncate func()
	// row screens the row the running trigger is at. The writer is one
	// connection, which runs one trigger at a time.
	row func(value string, isJSON bool) string
}

const (
	settledRowFunction  = "settled_row"
	settledTextFunction = "settled_text"
	releasedFunction    = "settled_released"
)

// releaseFindings needs no chat: only chats with findings are looked at.
func releaseFindings(tables []SettledText) string {
	var out strings.Builder
	out.WriteString(`UPDATE stored_text_screenings SET found = ` + releasedFunction + `() WHERE found IS NOT NULL
	AND NOT EXISTS (SELECT 1 FROM stored_text_screenings t JOIN sessions s ON s.id = t.session_id
		WHERE t.screened = '' AND s.root_session_id = stored_text_screenings.session_id)`)
	for _, t := range tables {
		fmt.Fprintf(&out, `
	AND NOT EXISTS (SELECT 1 FROM "%s" r JOIN sessions s ON s.id = r."%s"
		WHERE s.root_session_id = stored_text_screenings.session_id AND NOT (%s))`, t.Table, t.Session, t.Ended("r."))
	}
	return out.String()
}

func settledTriggers(tables []SettledText, release string) string {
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
	%[8]s;
END;
`, t.Table, event[:6], event, t.Ended("NEW."), t.Session, settledRowFunction, strings.Join(set, ", "), release)
		}
		fmt.Fprintf(&out, `CREATE TEMP TRIGGER IF NOT EXISTS "settled_%[1]s_DELETE" AFTER DELETE ON main."%[1]s"
WHEN NOT (%[2]s)
BEGIN
	%[3]s;
END;
`, t.Table, t.Ended("OLD."), release)
	}
	return out.String()
}

// open opens the writer with a driver of its own, which holds the functions.
func (r *settledRule) open(dsn string, observe CommitObserver) (*sql.DB, error) {
	own := &sqlite.Driver{}
	if err := errors.Join(own.RegisterScalarFunction(settledRowFunction, 2, r.prepare),
		own.RegisterScalarFunction(settledTextFunction, 2, r.value),
		own.RegisterScalarFunction(releasedFunction, 0, r.released)); err != nil {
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
	screened := r.row(value, kind == 1)
	r.replaced = r.replaced || screened != value
	return screened, nil
}

func (r *settledRule) released(*sqlite.FunctionContext, []driver.Value) (driver.Value, error) {
	r.replaced = true
	return nil, nil
}

// ended runs as the transaction ends, on the writer. The request it makes is
// served by another one, after the commit.
func (r *settledRule) ended(committed bool) {
	if r == nil {
		return
	}
	if committed && r.replaced {
		r.truncate()
	}
	r.replaced = false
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
