package worker

import (
	"context"
	"database/sql"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/owedresults"
)

// openResultTx records that the coordinator has not been shown the result the
// settlement recorded, unless the coordinator ended the round itself.
func openResultTx(ctx context.Context, qtx *db.Queries, tx *sql.Tx, jobID string, settled settlementOutcome) error {
	if settled.coordinatorKnows {
		return nil
	}
	return openOwedTx(ctx, qtx, tx, owedresults.KindWorkerResult, jobID)
}

// openQuestionTx records that the coordinator has not been shown the question
// the job parked with.
func openQuestionTx(ctx context.Context, qtx *db.Queries, tx *sql.Tx, jobID string) error {
	return openOwedTx(ctx, qtx, tx, owedresults.KindWorkerQuestion, jobID)
}

func openOwedTx(ctx context.Context, qtx *db.Queries, tx *sql.Tx, kind owedresults.Kind, jobID string) error {
	subject, err := qtx.GetWorkerCompletionSubject(ctx, jobID)
	if err != nil {
		return err
	}
	parent := strings.TrimSpace(subject.ParentSessionID)
	if parent == "" {
		return nil
	}
	return owedresults.OpenTx(ctx, tx, parent, owedresults.Occurrence{
		Kind: kind, SourceID: jobID, Attempt: subject.Attempt,
	}, time.Now().UTC())
}
