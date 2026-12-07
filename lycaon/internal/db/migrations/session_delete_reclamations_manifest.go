package migrations

import (
	"crypto/sha256"
	"fmt"
)

const sessionDeleteReclamationsShape = "4a11c8aa801cdc94df38e339d9426b292f5ae76a85bb4a0e90df18499810eff6"

var sessionDeleteReclamationsStep = Step{
	ID:       "session-delete-reclamations",
	From:     Baseline{Revision: 5, Shape: folderVariablesShape},
	To:       Baseline{Revision: 5, Shape: sessionDeleteReclamationsShape},
	Checksum: "510ebc3bf06d07fcabf71b1c81291bc3735a2f3a67de325a9328061c270d3d9d",
}

// WithSessionDeleteReclamations extends every registered format through folder
// variable storage to decouple source_chat_files from synchronous session
// cascades and add durable session delete reclamation tracking.
func (r *Registry) WithSessionDeleteReclamations(target Baseline) (*Registry, error) {
	previous := sessionDeleteReclamationsStep.From
	sealed, err := r.WithFolderVariables(previous)
	if err != nil {
		return nil, err
	}
	part := sessionDeleteReclamationsPart()
	if target != sessionDeleteReclamationsStep.To || fmt.Sprintf("%x", sha256.Sum256(part.Source)) != sessionDeleteReclamationsStep.Checksum {
		return nil, fmt.Errorf("unrecognized session delete reclamations storage format (got %s, want %s)", target.Shape, sessionDeleteReclamationsStep.To.Shape)
	}
	sealed.formatSteps[previous] = composeStep(sessionDeleteReclamationsStep, part)
	sealed.current = target
	return sealed, nil
}
