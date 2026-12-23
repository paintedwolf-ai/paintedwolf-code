package shell

import (
	"context"
	"errors"
	"fmt"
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
	mainCacheBytes = 2 << 20 // PRAGMA cache_size=-2048
	tempHeadroom   = 1 << 20
	tempBytes      = sessionCeiling - howlBytes - mainCacheBytes - deliveryBytes
	sessionBytes   = howlBytes + mainCacheBytes + tempHeadroom + deliveryBytes
)

// withTemp runs work with the temp schema at its full ceiling.
func (s *session) withTemp(ctx context.Context, work func() error) (err error) {
	if err := s.growTemp(ctx); err != nil {
		return err
	}
	defer func() { err = errors.Join(err, s.settleTemp(context.WithoutCancel(ctx))) }()
	return work()
}

// growTemp raises the temp ceiling to tempBytes for one statement.
func (s *session) growTemp(ctx context.Context) error {
	extra := int64(tempBytes - tempHeadroom)
	release, err := s.store.in.Budget.Reserve(ctx, s.store.leases["main"].RootID, extra-s.store.tempKept)
	if err != nil {
		return err
	}
	kept := s.store.tempGrowth
	s.store.tempGrowth = func() {
		release()
		if kept != nil {
			kept()
		}
	}
	return s.store.tempCeiling(ctx, tempBytes)
}

// settleTemp keeps the session charged only for the temp pages that remain.
func (s *session) settleTemp(ctx context.Context) error {
	var count, size int64
	if err := s.store.c.QueryRowContext(ctx, "PRAGMA temp.page_count").Scan(&count); err != nil {
		return err
	}
	if err := s.store.c.QueryRowContext(ctx, "PRAGMA temp.page_size").Scan(&size); err != nil {
		return err
	}
	kept := min(count*size, int64(tempBytes-tempHeadroom))
	s.store.releaseTemp()
	if kept > 0 {
		release, err := s.store.in.Budget.Reserve(ctx, s.store.leases["main"].RootID, kept)
		if err != nil {
			return err
		}
		s.store.tempGrowth, s.store.tempKept = release, kept
	}
	return s.store.tempCeiling(ctx, tempHeadroom+kept)
}

func (s *workspaceStore) releaseTemp() {
	if s.tempGrowth != nil {
		s.tempGrowth()
	}
	s.tempGrowth, s.tempKept = nil, 0
}

func (s *workspaceStore) tempCeiling(ctx context.Context, bytes int64) error {
	var size, limit int64
	if err := s.c.QueryRowContext(ctx, "PRAGMA temp.page_size").Scan(&size); err != nil {
		return err
	}
	if err := s.c.QueryRowContext(ctx, fmt.Sprintf("PRAGMA temp.max_page_count=%d", bytes/size)).Scan(&limit); err != nil {
		return err
	}
	if limit <= 0 || limit*size > bytes {
		return fail(BudgetExceeded, "workspace quota exceeded")
	}
	return nil
}
