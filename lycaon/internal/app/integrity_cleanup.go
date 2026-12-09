package app

import (
	"context"

	"github.com/lycaon/lycaon/internal/db"
)

// cleanupRequiresIntegrity reports a runner's declared afterIntegrity.
func cleanupRequiresIntegrity(name string) bool {
	for _, runner := range serveRunners {
		if runner.name == name {
			return runner.afterIntegrity
		}
	}
	return false
}

func afterIntegrityAudit(database *db.Store, run func(context.Context) error) func(context.Context) error {
	return func(ctx context.Context) error {
		if err := database.WaitForIntegrityAudit(ctx); err != nil {
			return err
		}
		return run(ctx)
	}
}

func runStoreIntegrityAudit(ctx context.Context, database *db.Store, ready func() error) error {
	pending, err := database.IntegrityAuditPending(ctx)
	if err != nil {
		return err
	}
	if pending {
		if err := db.AuditIntegrity(ctx, database); err != nil {
			return err
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if ready != nil {
		if err := ready(); err != nil {
			return err
		}
	}
	<-ctx.Done()
	return ctx.Err()
}
