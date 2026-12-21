package watch

import (
	"context"
	"database/sql"

	awaitstore "github.com/lycaon/lycaon/internal/await"
)

// Active registration rows are the reservation ledger. Count after all state
// changes, so Keep can transfer slots from the proposal in one transaction.
func reserveSampledAlternatives(ctx context.Context, tx *sql.Tx, conditions []awaitstore.Condition) error {
	for _, c := range conditions {
		switch c.Kind {
		case "git_ref", "file_change", "http_ready", "port_ready":
			var count int
			if err := tx.QueryRowContext(ctx, countSampledAlternativesSQL, MaxSamplerSubscribers+1).Scan(&count); err != nil {
				return err
			}
			if count > MaxSamplerSubscribers {
				return &CapacityError{SamplerLimit: MaxSamplerSubscribers}
			}
			return nil
		}
	}
	return nil
}
