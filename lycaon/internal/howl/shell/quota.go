package shell

import (
	"context"
	"errors"

	"github.com/lycaon/lycaon/internal/howl/hardening"
)

const PageBytes = 4096
const RootBytes = 64 << 20

var ErrQuota = errors.New("workspace storage limit")

// Quota is ErrQuota with the storage limit that was reached.
func Quota(bound hardening.Bound, most int64) error {
	return errors.Join(ErrQuota, &hardening.Limit{Bound: bound, Max: most})
}

// ErrContended reports that other work holds what this needs. Trying again
// can succeed without freeing any space.
var ErrContended = errors.New("other work is using this database")

// publish performs all page growth checks after recording the receipt. Read-
// only bootstrap uses a private memory database, never a persistent callback.
func (s *workspaceStore) publish(ctx context.Context, ids []string, commit func() error) error {
	if s.policy.ReadOnly {
		return s.in.Broker.Guard(ctx, ids, commit)
	}
	l := s.leases["main"]
	if l.Publish == nil {
		return fail(Admission, "missing publish callback")
	}
	var page, count int64
	if err := s.c.QueryRowContext(ctx, "PRAGMA main.page_size").Scan(&page); err != nil {
		return err
	}
	if err := s.c.QueryRowContext(ctx, "PRAGMA main.page_count").Scan(&count); err != nil {
		return err
	}
	if page <= 0 || count <= 0 || count > RootBytes/page {
		return Quota(hardening.BoundDatabase, RootBytes)
	}
	return s.in.Broker.Guard(ctx, ids, func() error { return l.Publish(ctx, page*count, commit) })
}

func (s *workspaceStore) acquireWriter(ctx context.Context) error {
	if s.writer != nil {
		return ctx.Err()
	}
	l := s.leases["main"]
	if l.ReadOnly || l.Acquire == nil {
		return fail(Admission, "no durable write authority")
	}
	if err := l.Validate(ctx); err != nil {
		return err
	}
	release, err := l.Acquire(ctx)
	if err != nil {
		return err
	}
	if release == nil {
		return fail(Admission, "missing reservation")
	}
	s.writer = release
	return nil
}
func (s *workspaceStore) releaseWriter() {
	if s.writer != nil {
		s.writer()
		s.writer = nil
	}
}
