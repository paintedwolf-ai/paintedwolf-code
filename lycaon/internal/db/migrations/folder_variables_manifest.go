package migrations

import (
	"crypto/sha256"
	"fmt"
)

const folderVariablesShape = "247fbc7554fac3d656f70d1434f5b515e7c54e0fe0fbcfb459be22dd76df24e6"

var folderVariablesStep = Step{
	ID:       "folder-variables",
	From:     Baseline{Revision: 5, Shape: progressVerificationShape},
	To:       Baseline{Revision: 5, Shape: folderVariablesShape},
	Checksum: "896f1ecf00fd7f43703334e80d2a911aa77aa895a9e861e14de2905af102fdbc",
}

// WithFolderVariables extends every registered format through progress
// verification to add the stored folder variable column and unique index.
func (r *Registry) WithFolderVariables(target Baseline) (*Registry, error) {
	previous := folderVariablesStep.From
	sealed, err := r.WithProgressVerification(previous)
	if err != nil {
		return nil, err
	}
	part := folderVariablesPart()
	if target != folderVariablesStep.To || fmt.Sprintf("%x", sha256.Sum256(part.Source)) != folderVariablesStep.Checksum {
		return nil, fmt.Errorf("unrecognized folder variables storage format (got %s, want %s)", target.Shape, folderVariablesStep.To.Shape)
	}
	sealed.formatSteps[previous] = composeStep(folderVariablesStep, part)
	sealed.current = target
	return sealed, nil
}
