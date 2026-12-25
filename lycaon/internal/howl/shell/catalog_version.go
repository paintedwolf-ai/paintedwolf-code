package shell

import (
	"context"
	"fmt"

	"github.com/lycaon/lycaon/internal/howl/internal/sqlconn"
)

// catalogVersion names the layout of a saved database. It advances with an
// upgrade step once a release has written it.
const catalogVersion = 1

func (s *workspaceStore) checkVersion(ctx context.Context, alias string) error {
	var version int
	err := s.c.QueryRowContext(ctx, "PRAGMA "+quote(alias)+".user_version").Scan(&version)
	if err != nil {
		return err
	}
	if version != catalogVersion {
		return fail(Recovery, "unsupported workspace catalog version")
	}
	return nil
}

func (s *workspaceStore) stampVersion(ctx context.Context, alias string) error {
	_, err := s.c.ExecContext(ctx, fmt.Sprintf("PRAGMA %s.user_version=%d", quote(alias), catalogVersion))
	return err
}

// openCatalog checks the layout of the main database and brings the relations
// and views the host declares there up to date. Readers and attached databases
// leave them as they are.
func (s *workspaceStore) openCatalog(ctx context.Context) error {
	if err := s.validateSchema(ctx, "main"); err != nil {
		return err
	}
	if s.policy.ReadOnly {
		return nil
	}
	if current, err := s.derivedCurrent(ctx); err != nil || current {
		return err
	}
	if err := s.acquireWriter(ctx); err != nil {
		return err
	}
	if err := sqlconn.Change(ctx, s.c, "BEGIN IMMEDIATE"); err != nil {
		return err
	}
	// Another connection may have written before the lock was taken.
	if err := s.pin(ctx); err != nil {
		return err
	}
	if err := s.refreshDerived(ctx); err != nil {
		return err
	}
	if err := s.validateSchema(ctx, "main"); err != nil {
		return err
	}
	if err := s.publish(ctx, []string{s.leases["main"].RootID}, func() error {
		return sqlconn.Change(ctx, s.c, "COMMIT")
	}); err != nil {
		return err
	}
	s.releaseWriter()
	return nil
}
