package migrations

import (
	"crypto/sha256"
	"fmt"
)

const workerMessageKindsShape = "374b12661d8af3966aa12e04cb724a42295bb50671c0b399a3156a303a563008"

var workerMessageKindsStep = Step{
	ID:       "worker-message-kinds",
	From:     Baseline{Revision: 5, Shape: sessionDeleteReclamationsShape},
	To:       Baseline{Revision: 5, Shape: workerMessageKindsShape},
	Checksum: "5e8dbea576cd79266a770591f67f35f580c1b341a34878dd8d8f839def001056",
}

// WithWorkerMessageKinds extends every registered format through session delete
// reclamations to the typed coordinator rows of worker sessions.
func (r *Registry) WithWorkerMessageKinds(target Baseline) (*Registry, error) {
	previous := workerMessageKindsStep.From
	sealed, err := r.WithSessionDeleteReclamations(previous)
	if err != nil {
		return nil, err
	}
	part := workerMessageKindsPart()
	if target != workerMessageKindsStep.To || fmt.Sprintf("%x", sha256.Sum256(part.Source)) != workerMessageKindsStep.Checksum {
		return nil, fmt.Errorf("unrecognized worker message kinds storage format (got %s, want %s)", target.Shape, workerMessageKindsStep.To.Shape)
	}
	sealed.formatSteps[previous] = composeStep(workerMessageKindsStep, part)
	sealed.current = target
	return sealed, nil
}
