package watch

import (
	"context"
	"database/sql"
	"fmt"

	awaitstore "github.com/lycaon/lycaon/internal/await"
)

// Active registration rows are the reservation ledger. Count after all state
// changes, so Keep can transfer slots from the proposal in one transaction.
func reserveSampledAlternatives(ctx context.Context, tx *sql.Tx, conditions []awaitstore.Condition) error {
	for _, c := range conditions {
		switch c.Kind {
		case "git_ref", "file_change", "http_ready", "port_ready":
			var count int
			if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM (
            SELECT 1 FROM watch_registrations wr JOIN json_each(wr.conditions_json) c
            WHERE wr.state IN ('live','enabled') AND json_extract(c.value,'$.kind') IN
                ('git_ref','file_change','http_ready','port_ready') LIMIT ?
        )`, MaxSamplerSubscribers+1).Scan(&count); err != nil {
				return err
			}
			if count > MaxSamplerSubscribers {
				return &ValidationError{Code: "WATCH_CAPACITY_REACHED", Field: "conditions", Message: fmt.Sprintf("At most %d probes can run. Pause or cancel another sampled watch, or remove a sampled condition.", MaxSamplerSubscribers)}
			}
			return nil
		}
	}
	return nil
}
