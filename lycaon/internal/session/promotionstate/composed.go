package promotionstate

import (
	"context"
	"errors"
	"fmt"

	"github.com/lycaon/lycaon/internal/overlayplan"
	"github.com/lycaon/lycaon/internal/resultlineage"
	"github.com/lycaon/lycaon/pkg/api"
)

// Compose lands open results on the project one after the other, in the order
// of jobIDs, and writes nothing. A result that does not land is left out of
// what the next ones land on.
type Compose func(ctx context.Context, open OpenResults, jobIDs []string) (Composed, error)

// Composed is what landing some results in turn would do.
type Composed struct {
	// ID names the results in their order together with every file of the project
	// that was read for them.
	ID      string
	Results []ComposedResult
}

// ComposedResult is one result as it lands on those before it.
type ComposedResult struct {
	JobID string
	Lands bool
	Files []ComposedFile
}

// ComposedFile is a file the result changes there. Needs is what keeps it from
// landing, and empty when nothing does.
type ComposedFile struct {
	RootID, Rel, Change string
	Needs               overlayplan.Reason
}

// ComposeReason is why results cannot be composed.
type ComposeReason string

const (
	// ComposeIneligible means the result is not one that waits to land.
	ComposeIneligible ComposeReason = "result_ineligible"
	// ComposeUnreadable means the result, or the project where it lands, cannot be read.
	ComposeUnreadable ComposeReason = "result_unreadable"
	// ComposeBaseMissing means the result builds on one that was not named.
	ComposeBaseMissing ComposeReason = "predecessor_missing"
	// ComposeBaseBlocked means the result carries changes that cannot land.
	ComposeBaseBlocked ComposeReason = "ancestry_invalid"
	// ComposeTooMany means more results than one composition takes.
	ComposeTooMany ComposeReason = "too_many_results"
	// ComposeTooLarge means more changes than one composition takes.
	ComposeTooLarge ComposeReason = "preview_too_large"
	// ComposeNotCoordinator means that only the coordinator may compose results.
	ComposeNotCoordinator ComposeReason = "coordinator_only"
)

// ComposeRefusedError says why results were not composed. Count and Limit are
// of results or files, and Bytes and MaxBytes of what the files hold.
type ComposeRefusedError struct {
	Reason ComposeReason
	JobID  string
	Count  int
	Limit  int
	Bytes  int64

	MaxBytes int64
	Err      error
}

func (e *ComposeRefusedError) Error() string {
	return fmt.Sprintf("compose results: %s (job %q)", e.Reason, e.JobID)
}

func (e *ComposeRefusedError) Unwrap() error { return e.Err }

// SetCompose names what composes results.
func (m *Service) SetCompose(compose Compose) { m.compose = compose }

// Compose lands results of a chat in turn without writing.
func (m *Service) Compose(ctx context.Context, sessionID string, tasks []api.WorkerTask, lineage *resultlineage.Lineage, from PlanSources, jobIDs []string) (Composed, error) {
	if from.Results == nil || m.compose == nil {
		return Composed{}, errors.New("no source composes results")
	}
	results, err := from.Results(ctx, sessionID)
	if err != nil {
		return Composed{}, err
	}
	return m.compose(ctx, OpenResults{
		SessionID: sessionID, Lineage: lineage, Tasks: tasks, Files: Landings,
		Shelved: func(jobID string) bool { return results[jobID].Shelved },
	}, jobIDs)
}
