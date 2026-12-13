package db

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
)

// ErrDatabaseClosed is database/sql's own error for use of a closed *sql.DB.
// The package does not export it, so it is read once from a closed handle and
// matched by identity; IsDatabaseClosed is the one test every caller uses.
var ErrDatabaseClosed = closedDatabaseError()

// IsDatabaseClosed reports an operation refused because its *sql.DB was closed.
func IsDatabaseClosed(err error) bool {
	return ErrDatabaseClosed != nil && errors.Is(err, ErrDatabaseClosed)
}

func closedDatabaseError() error {
	handle := sql.OpenDB(unopenedConnector{})
	_ = handle.Close()
	return handle.PingContext(context.Background())
}

// unopenedConnector backs the closed handle; a closed *sql.DB never connects.
type unopenedConnector struct{}

func (unopenedConnector) Connect(context.Context) (driver.Conn, error) { return nil, driver.ErrBadConn }
func (unopenedConnector) Driver() driver.Driver                        { return nil }
