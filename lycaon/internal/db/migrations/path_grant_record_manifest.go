package migrations

import (
	"crypto/sha256"
	"fmt"
)

const pathGrantRecordShape = "d451eafb5d553d4bfb9ffa4b56156b875503e3bcb7b50d156898d1e128534ce1"

var pathGrantRecordStep = Step{
	ID:       "path-grant-record",
	From:     Baseline{Revision: 5, Shape: checkpointFamilyScopesShape},
	To:       Baseline{Revision: 5, Shape: pathGrantRecordShape},
	Checksum: "4f680313f613061b9f9da7f5658d665e0c0557f6494ed24a28f026833d133a51",
}

// WithPathGrantRecord extends the checkpoint family scopes format to rewrite
// legacy path grant deltas as generic_grant records with path predicates and
// constrain chat_grants to the remaining kinds.
func (r *Registry) WithPathGrantRecord(target Baseline) (*Registry, error) {
	previous := pathGrantRecordStep.From
	sealed, err := r.WithCheckpointFamilyScopes(previous)
	if err != nil {
		return nil, err
	}
	part := PathGrantRecord()
	if target != pathGrantRecordStep.To || fmt.Sprintf("%x", sha256.Sum256(part.Source)) != pathGrantRecordStep.Checksum {
		return nil, fmt.Errorf("unrecognized path grant record storage format (got %s, want %s; checksum got %x, want %s)", target.Shape, pathGrantRecordStep.To.Shape, sha256.Sum256(part.Source), pathGrantRecordStep.Checksum)
	}
	sealed.formatSteps[previous] = composeStep(pathGrantRecordStep, part)
	sealed.current = target
	return sealed, nil
}
