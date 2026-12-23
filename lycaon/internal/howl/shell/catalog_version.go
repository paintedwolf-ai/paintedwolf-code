package shell

import (
	"context"
	"fmt"
	"strings"
)

// Version 0 is the exact original private layout. Version 1 adds a parallel
// receipt table. The prior catalog and receipts are retained in place, so
// migration never copies a user table or rewrites a historical receipt.
// An absent affected count means unknown, never a failed conditional claim.
const catalogVersion = 1
const affectedSchema = "CREATE TABLE howl_affected(generation INTEGER PRIMARY KEY,rows INTEGER NOT NULL CHECK(rows>=0))"

func (s *workspaceStore) catalogVersion(ctx context.Context, alias string) (int, error) {
	var version int
	err := s.c.QueryRowContext(ctx, "PRAGMA "+quote(alias)+".user_version").Scan(&version)
	if err != nil {
		return 0, err
	}
	if version < 0 || version > catalogVersion {
		return 0, fail(Recovery, "unsupported workspace catalog version")
	}
	return version, nil
}

// Validate every previous declaration and reservation before starting DDL.
// Recheck the previous generation under the writer. The rollback journal
// retains the prior header and catalog until the entire validated upgrade
// publishes. Reader opens and secondary databases never trigger upgrades.
func (s *workspaceStore) openCatalog(ctx context.Context) error {
	v, err := s.catalogVersion(ctx, "main")
	if err != nil {
		return err
	}
	if err := s.validateSchema(ctx, "main"); err != nil {
		return err
	}
	s.catalog = v
	if s.policy.ReadOnly {
		return nil
	}
	current, err := s.derivedCurrent(ctx)
	if err != nil || current && v == catalogVersion {
		return err
	}
	if err := s.acquireWriter(ctx); err != nil {
		return err
	}
	if _, err = s.c.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
		return err
	}
	if err := s.pin(ctx); err != nil {
		return err
	}
	if err := s.validateSchema(ctx, "main"); err != nil {
		return err
	}
	if locked, err := s.catalogVersion(ctx, "main"); err != nil {
		return err
	} else if locked != v {
		return fail(Stale, "changed catalog")
	}
	if v != catalogVersion {
		if err := s.installCurrent(ctx, "main"); err != nil {
			return err
		}
	}
	if err := s.refreshDerived(ctx); err != nil {
		return err
	}
	if err := s.validateSchema(ctx, "main"); err != nil {
		return err
	}
	if err := s.publish(ctx, []string{s.leases["main"].RootID}, func() error {
		_, e := s.c.ExecContext(ctx, "COMMIT")
		return e
	}); err != nil {
		return err
	}
	s.catalog = catalogVersion
	s.releaseWriter()
	return nil
}

func (s *workspaceStore) installCurrent(ctx context.Context, alias string) error {
	ddl := strings.Replace(affectedSchema, "CREATE TABLE ", "CREATE TABLE "+quote(alias)+".", 1)
	if _, err := s.c.ExecContext(ctx, ddl); err != nil {
		return err
	}
	_, err := s.c.ExecContext(ctx, fmt.Sprintf("PRAGMA %s.user_version=%d", quote(alias), catalogVersion))
	return err
}
