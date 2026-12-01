package db

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"

	"github.com/lycaon/lycaon/internal/descriptors"
	"modernc.org/sqlite"
)

// OpenCatalog bounds each physical connection, including its WAL, SHM,
// rollback journal and temporary native opens, through its real driver close.
func OpenCatalog(dsn string) (*sql.DB, error) {
	inner, err := sqlite.NewConnector(dsn)
	if err != nil {
		return nil, err
	}
	return sql.OpenDB(catalogConnector{inner}), nil
}

type catalogConnector struct{ driver.Connector }
type catalogConn struct {
	sqliteConn
	lease *descriptors.Lease
}

func (c catalogConnector) Connect(ctx context.Context) (driver.Conn, error) {
	lease, ok := descriptors.Process().TryAcquire(descriptors.Catalog, 8)
	if !ok {
		return nil, descriptors.ErrCapacity
	}
	raw, err := c.Connector.Connect(ctx)
	if err != nil {
		lease.Release()
		descriptors.Process().NoteError(err)
		return nil, err
	}
	conn, ok := raw.(sqliteConn)
	if !ok {
		_ = raw.Close()
		lease.Release()
		return nil, errors.New("unsupported catalog SQLite connection")
	}
	return &catalogConn{sqliteConn: conn, lease: lease}, nil
}
func (c *catalogConn) Close() error {
	err := c.sqliteConn.Close()
	c.lease.Release()
	return err
}
