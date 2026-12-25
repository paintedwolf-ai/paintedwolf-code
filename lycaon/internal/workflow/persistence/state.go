package persistence

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/lycaon/lycaon/internal/timelayout"
	"time"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/pkg/api"
)

type State struct {
	transactions *Transactions
}

func (s *State) UpdateVars(ctx context.Context, run *api.WorkflowRun, projectDir string, vars map[string]any) error {
	if run == nil {
		return fmt.Errorf("workflow run required")
	}
	if vars == nil {
		vars = map[string]any{}
	}
	b, err := json.Marshal(vars)
	if err != nil {
		return err
	}
	tx, err := s.transactions.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	now := time.Now().UTC()
	n, err := db.New(tx).UpdateWorkflowRunVars(ctx, db.UpdateWorkflowRunVarsParams{
		ProjectDir: projectDir,
		VarsJson:   string(b),
		UpdatedAt:  timelayout.Format(now),
		ID:         run.ID,
		Revision:   run.Revision,
	})
	if err != nil {
		return err
	}
	if n == 0 {
		_ = tx.Rollback()
		return s.transactions.revisionConflict(ctx, run.ID, run.Revision)
	}
	next := *run
	next.Revision++
	next.UpdatedAt = now
	if err := s.transactions.enqueueRunTx(ctx, tx, &next, api.WorkflowEventKindRunUpdated, ""); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	*run = next
	s.transactions.outbox.Notify()
	return nil
}
