package migrations

import (
	"crypto/sha256"
	"fmt"
)

const sessionEntrySlotsShape = "0000000000000000000000000000000000000000000000000000000000000000"

var sessionEntrySlotsStep = Step{
	ID:       "session-entry-slots",
	From:     Baseline{Revision: 5, Shape: sessionDeleteReclamationsShape},
	To:       Baseline{Revision: 5, Shape: sessionEntrySlotsShape},
	Checksum: "8f8247ccdffe9603fefdb9c5972ef2bb13dd77a179e3c0003dc5cbad343bbbf2",
}

// WithSessionEntrySlots extends every registered format through session
// delete reclamations so session_entries keeps only transcript slot order.
func (r *Registry) WithSessionEntrySlots(target Baseline) (*Registry, error) {
	previous := sessionEntrySlotsStep.From
	sealed, err := r.WithSessionDeleteReclamations(previous)
	if err != nil {
		return nil, err
	}
	part := sessionEntrySlotsPart()
	if target != sessionEntrySlotsStep.To || fmt.Sprintf("%x", sha256.Sum256(part.Source)) != sessionEntrySlotsStep.Checksum {
		return nil, fmt.Errorf("unrecognized session entry slots storage format (got %s, want %s)", target.Shape, sessionEntrySlotsStep.To.Shape)
	}
	sealed.formatSteps[previous] = composeStep(sessionEntrySlotsStep, part)
	sealed.current = target
	return sealed, nil
}
