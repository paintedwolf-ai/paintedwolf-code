package sourcecatalog

import (
	"context"
	"database/sql"
	"sync"

	"github.com/google/uuid"
)

const projectionSchema = `
CREATE TABLE IF NOT EXISTS projection_meta (
 id TEXT PRIMARY KEY, rows INTEGER NOT NULL DEFAULT 0
) WITHOUT ROWID;
CREATE TABLE IF NOT EXISTS projection_rows (
 projection TEXT NOT NULL, rank INTEGER NOT NULL, address TEXT NOT NULL,
 parent TEXT NOT NULL, directory INTEGER NOT NULL, ancillary INTEGER NOT NULL,
 subtree_end INTEGER NOT NULL, body BLOB NOT NULL,
 PRIMARY KEY(projection,rank)
) WITHOUT ROWID;
CREATE UNIQUE INDEX IF NOT EXISTS projection_address ON projection_rows(projection,address) WHERE ancillary=0;
`

// ProjectionRows holds an optional materialized projection in the shared index.
// The builder writes bounded batches and publishes only after it finishes.
type ProjectionRows struct {
	db      *sql.DB
	store   *indexStore
	id      string
	release func()
	once    sync.Once
}

func (c *Directories) NewProjectionRows(ctx context.Context, projectID string, root Root) (*ProjectionRows, error) {
	store, err := c.trees.indexStore(ctx, projectID, root)
	if err != nil {
		return nil, err
	}
	return newProjectionRows(ctx, store)
}

func newProjectionRows(ctx context.Context, store *indexStore) (*ProjectionRows, error) {
	db, release, err := store.stores.Directories.acquirePresentation(ctx)
	if err != nil {
		return nil, err
	}
	unwrite, err := store.writer.Write(ctx, store.writable)
	if err != nil {
		release()
		return nil, err
	}
	defer unwrite()
	id := uuid.NewString()
	if _, err := db.ExecContext(ctx, "INSERT INTO projection_meta(id) VALUES(?)", id); err != nil {
		release()
		return nil, err
	}
	store.mu.Lock()
	store.projections++
	store.mu.Unlock()
	return &ProjectionRows{db: db, store: store, id: id, release: func() {
		store.mu.Lock()
		store.projections--
		store.mu.Unlock()
		release()
	}}, nil
}

func (p *ProjectionRows) Release(ctx context.Context) error {
	for {
		unwrite, err := p.store.writer.Write(ctx, p.store.writable)
		if err != nil {
			return err
		}
		result, err := p.db.ExecContext(ctx, `DELETE FROM projection_rows WHERE projection=? AND rank IN
   (SELECT rank FROM projection_rows WHERE projection=? ORDER BY rank LIMIT 1000)`, p.id, p.id)
		unwrite()
		if err != nil {
			return err
		}
		count, err := result.RowsAffected()
		if err != nil {
			return err
		}
		if count == 0 {
			break
		}
	}
	unwrite, err := p.store.writer.Write(ctx, p.store.writable)
	if err != nil {
		return err
	}
	defer unwrite()
	_, err = p.db.ExecContext(ctx, "DELETE FROM projection_meta WHERE id=?", p.id)
	return err
}
func (p *ProjectionRows) Close() { p.once.Do(p.release) }
