package migrations

import (
	"crypto/sha256"
	"fmt"
)

const sessionEntrySlotsShape = "b8f32cfd0cf261a6338366405f0293a026601c62470fbf904e932e584c0559f4"

var sessionEntrySlotsStep = Step{
	ID:       "session-entry-slots",
	From:     Baseline{Revision: 5, Shape: checkpointFamilyScopesShape},
	To:       Baseline{Revision: 5, Shape: sessionEntrySlotsShape},
	Checksum: "c344bfb4dd1977f695d86e2c8b5a678939b43d5e31988710db4e4e9bedf32f37",
}

// WithSessionEntrySlots extends every registered format through checkpoint
// family scopes so session_entries keeps only transcript slot order and
// rewinds reach model outputs by message.
func (r *Registry) WithSessionEntrySlots(target Baseline) (*Registry, error) {
	previous := sessionEntrySlotsStep.From
	sealed, err := r.WithCheckpointFamilyScopes(previous)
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
