package shell

import (
	"context"
	"errors"
	"fmt"

	"github.com/lycaon/lycaon/internal/howl/hardening"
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

// withTemp runs work with the temp schema at its full ceiling.
func (s *session) withTemp(ctx context.Context, work func() error) (err error) {
	if err := s.growTemp(ctx); err != nil {
		return err
	}
	defer func() { err = errors.Join(err, s.settleTemp(context.WithoutCancel(ctx))) }()
	return work()
}

// tempStep is the unit the temp charge grows and shrinks by.
const tempStep = 1 << 20

// growTemp raises the temp ceiling to tempBytes for one statement.
func (s *session) growTemp(ctx context.Context) error {
	for held := len(s.store.tempGrowth) * tempStep; held < tempBytes-tempHeadroom; held += tempStep {
		release, err := s.store.in.Budget.Reserve(ctx, s.store.leases["main"].RootID, int64(min(tempStep, tempBytes-tempHeadroom-held)))
		if err != nil {
			return err
		}
		s.store.tempGrowth = append(s.store.tempGrowth, release)
	}
	return s.store.tempCeiling(ctx, tempBytes)
}

// settleTemp gives back what the remaining temp pages do not need. It never
// asks for memory: the statement may be saved already, and what another
// operation took meanwhile cannot turn that into a failure.
func (s *session) settleTemp(ctx context.Context) error {
	var count, size int64
	if err := s.store.c.QueryRowContext(ctx, "PRAGMA temp.page_count").Scan(&count); err != nil {
		return err
	}
	if err := s.store.c.QueryRowContext(ctx, "PRAGMA temp.page_size").Scan(&size); err != nil {
		return err
	}
	steps := min(int((count*size+tempStep-1)/tempStep), len(s.store.tempGrowth))
	s.store.releaseTemp(steps)
	return s.store.tempCeiling(ctx, min(tempHeadroom+int64(steps)*tempStep, tempBytes))
}

func (s *workspaceStore) releaseTemp(keep int) {
	for _, release := range s.tempGrowth[keep:] {
		release()
	}
	s.tempGrowth = s.tempGrowth[:keep]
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
		return reached(hardening.BoundDatabase, RootBytes)
	}
	return nil
}
