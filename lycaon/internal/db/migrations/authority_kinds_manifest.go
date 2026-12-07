package migrations

import (
	"crypto/sha256"
	"fmt"
)

const authorityKindsShape = "2dd7be8d3cfbfaf55c9c32841511ecb5503a7c036657a8bd08c8d5e06275ecc7"

var authorityKindsStep = Step{
	ID:       "authority-kinds",
	From:     Baseline{Revision: 5, Shape: capabilityGrantStoreShape},
	To:       Baseline{Revision: 5, Shape: authorityKindsShape},
	Checksum: "e63a4e3ab0f9440352987e16229d978b9b773a7a4aed187189f09ad708d5fd4b",
}

// WithAuthorityKinds extends every registered format through capability-grant-store
// to rename generic_grant to grant, rewrite any remaining retired authority kinds,
// strip retired delta fields, and constrain chat_grants to grant and ask_quiet.
func (r *Registry) WithAuthorityKinds(target Baseline) (*Registry, error) {
	previous := authorityKindsStep.From
	sealed, err := r.WithCapabilityGrantStore(previous)
	if err != nil {
		return nil, err
	}
	part := AuthorityKinds()
	if target != authorityKindsStep.To || fmt.Sprintf("%x", sha256.Sum256(part.Source)) != authorityKindsStep.Checksum {
		return nil, fmt.Errorf("unrecognized authority kinds format (got %s, want %s; checksum got %x, want %s)", target.Shape, authorityKindsStep.To.Shape, sha256.Sum256(part.Source), authorityKindsStep.Checksum)
	}
	sealed.formatSteps[previous] = composeStep(authorityKindsStep, part)
	sealed.current = target
	return sealed, nil
}
