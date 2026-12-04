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
	Checksum: "04102f6623029000bc5442db78d19d2c444e76a8f0e60df2d44db75af9985d16",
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
