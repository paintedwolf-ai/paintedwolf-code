package migrations

import (
	"crypto/sha256"
	_ "embed"
	"fmt"
)

const workerRoundBriefShape = "2fb47c3499af652363ce6750fb96ee2437c8a034d7ed5b54f9984b417de25192"

var workerRoundBriefStep = Step{
	ID:       "worker-round-brief",
	From:     Baseline{Revision: 5, Shape: checkpointFamilyScopesShape},
	To:       Baseline{Revision: 5, Shape: workerRoundBriefShape},
	Checksum: "1390c750809f29ae66cef3ef8368a737d1c4d01193c7eb4df313a39f4ad90d5d",
}

//go:embed worker_round_brief.sql
var workerRoundBriefSQL []byte

// WithWorkerRoundBrief extends every registered format through checkpoint
// family scopes to record each worker round's brief. Existing rounds keep an
// empty brief: nothing typed says which brief they started from.
func (r *Registry) WithWorkerRoundBrief(target Baseline) (*Registry, error) {
	previous := workerRoundBriefStep.From
	sealed, err := r.WithCheckpointFamilyScopes(previous)
	if err != nil {
		return nil, err
	}
	if target != workerRoundBriefStep.To || fmt.Sprintf("%x", sha256.Sum256(workerRoundBriefSQL)) != workerRoundBriefStep.Checksum {
		return nil, fmt.Errorf("unrecognized worker round brief storage format (got %s, want %s)", target.Shape, workerRoundBriefStep.To.Shape)
	}
	sealed.formatSteps[previous] = composeStep(workerRoundBriefStep, formatSQL(workerRoundBriefSQL, 0))
	sealed.current = target
	return sealed, nil
}
