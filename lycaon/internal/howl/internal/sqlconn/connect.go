// Package sqlconn opens SQLite without process-global modules or hooks.
package sqlconn

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"modernc.org/sqlite"
)

type connector struct {
	d    *sqlite.Driver
	path string
}

func (c connector) Connect(context.Context) (driver.Conn, error) { return c.d.Open(c.path) }
func (c connector) Driver() driver.Driver                        { return c.d }

// Open pins one physical connection for the duration of a command.
// The caller must close the connection before the pool.
func Open(ctx context.Context, d *sqlite.Driver, path string) (*sql.DB, *sql.Conn, error) {
	db := sql.OpenDB(connector{d, path})
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(0)
	conn, err := db.Conn(ctx)
	if err != nil {
		_ = db.Close()
		return nil, nil, err
	}
	return db, conn, nil
}
