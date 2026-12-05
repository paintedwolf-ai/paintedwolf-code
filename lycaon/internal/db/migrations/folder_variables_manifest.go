package migrations

import (
	"crypto/sha256"
	"fmt"
)

const folderVariablesShape = "6b0d35024bccede197c2eee6af08ac4a9addcda5b493769bc60f8501653e8691"

var folderVariablesStep = Step{
	ID:       "folder-variables",
	From:     Baseline{Revision: 5, Shape: pythonReceiptsShape},
	To:       Baseline{Revision: 5, Shape: folderVariablesShape},
	Checksum: "896f1ecf00fd7f43703334e80d2a911aa77aa895a9e861e14de2905af102fdbc",
}

// WithFolderVariables extends every registered format through Python
// receipt storage to add the stored folder variable column and unique index.
func (r *Registry) WithFolderVariables(target Baseline) (*Registry, error) {
	previous := folderVariablesStep.From
	sealed, err := r.WithPythonReceipts(previous)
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
