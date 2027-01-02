package shell

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/lycaon/lycaon/internal/howl/hardening"
	"github.com/lycaon/lycaon/internal/sourcegraph/relation"
)

// SQLite keeps every page of the in-memory temp and private catalog schemas,
// and up to cache_size pages of main. The session holds exactly those
// configured ceilings and one output batch, except that the temp schema may
// reach tempBytes only while a statement writes or the host records catalog
// state there. Otherwise the session holds the pages the temp schema still
// has plus tempHeadroom, and a read that would grow it fails as a budget
// limit. At its ceiling a session holds sessionCeiling, so a handoff (two
// sessions) or an export (a session and its image buffers) fits one
// evaluation memory account.
const (
	sessionCeiling = 32 << 20
	howlBytes      = 4 << 20
	mainCacheBytes = 2 << 20
	tempHeadroom   = 1 << 20
	tempBytes      = sessionCeiling - howlBytes - mainCacheBytes - deliveryBytes
	sessionBytes   = howlBytes + mainCacheBytes + tempHeadroom + deliveryBytes
)

// tempRoom is what the temp schema may hold beyond tempHeadroom, charged to the
// call's budget one tempStep at a time.
type tempRoom struct {
	conn   *sql.Conn
	budget relation.Budget
	root   string
	growth []func()
}

// withAll runs work with the temp schema at its full ceiling.
func (t *tempRoom) withAll(ctx context.Context, work func() error) (err error) {
	if err := t.grow(ctx); err != nil {
		return err
	}
	defer func() { err = errors.Join(err, t.settle(context.WithoutCancel(ctx))) }()
	return work()
}

// tempStep is the unit the temp charge grows and shrinks by.
const tempStep = 1 << 20

// grow raises the temp ceiling to tempBytes for one statement.
func (t *tempRoom) grow(ctx context.Context) error {
	for held := len(t.growth) * tempStep; held < tempBytes-tempHeadroom; held += tempStep {
		release, err := t.budget.Reserve(ctx, t.root, int64(min(tempStep, tempBytes-tempHeadroom-held)))
		if err != nil {
			return err
		}
		t.growth = append(t.growth, release)
	}
	return t.ceiling(ctx, tempBytes)
}

// settle gives back what the remaining temp pages do not need. It never
// asks for memory: the statement may be saved already, and what another
// operation took meanwhile cannot turn that into a failure.
func (t *tempRoom) settle(ctx context.Context) error {
	var count, size int64
	if err := t.conn.QueryRowContext(ctx, "PRAGMA temp.page_count").Scan(&count); err != nil {
		return err
	}
	if err := t.conn.QueryRowContext(ctx, "PRAGMA temp.page_size").Scan(&size); err != nil {
		return err
	}
	steps := min(int((count*size+tempStep-1)/tempStep), len(t.growth))
	t.release(steps)
	return t.ceiling(ctx, min(tempHeadroom+int64(steps)*tempStep, tempBytes))
}

func (t *tempRoom) release(keep int) {
	for _, release := range t.growth[keep:] {
		release()
	}
	t.growth = t.growth[:keep]
}

func (t *tempRoom) ceiling(ctx context.Context, bytes int64) error {
	var size, limit int64
	if err := t.conn.QueryRowContext(ctx, "PRAGMA temp.page_size").Scan(&size); err != nil {
		return err
	}
	if err := t.conn.QueryRowContext(ctx, fmt.Sprintf("PRAGMA temp.max_page_count=%d", bytes/size)).Scan(&limit); err != nil {
		return err
	}
	if limit <= 0 || limit*size > bytes {
		return reached(hardening.BoundDatabase, RootBytes)
	}
	return nil
}
