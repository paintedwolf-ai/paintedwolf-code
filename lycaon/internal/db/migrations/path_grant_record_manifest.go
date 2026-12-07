package migrations

import (
	"crypto/sha256"
	"fmt"
)

const pathGrantRecordShape = "8da2626ccd55bbeb188a077951e6bb1b49591b740d5357ae18be017087f4bbdd"

var pathGrantRecordStep = Step{
	ID:       "path-grant-record",
	From:     Baseline{Revision: 5, Shape: sessionDeleteReclamationsShape},
	To:       Baseline{Revision: 5, Shape: pathGrantRecordShape},
	Checksum: "2ccf6ebb2073bd6c6c12c2e1094565a0f57bf4b945791605c6961641903b021a",
}

// WithPathGrantRecord extends every registered format through session delete
// reclamations to rewrite legacy path grant deltas into unified generic_grant
// records with a path predicate and constrain chat_grants to the remaining kinds.
func (r *Registry) WithPathGrantRecord(target Baseline) (*Registry, error) {
	previous := pathGrantRecordStep.From
	sealed, err := r.WithSessionDeleteReclamations(previous)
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
