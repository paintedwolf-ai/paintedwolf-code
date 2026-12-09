package briefingstore

import (
	"fmt"

	wire "github.com/lycaon/lycaon/pkg/api"
)

// AttemptStatus is a target's stored attempt settlement. The store spells
// cancellation "cancelled"; the wire spells it "canceled".
type AttemptStatus string

const (
	AttemptIdle      AttemptStatus = "idle"
	AttemptPending   AttemptStatus = "pending"
	AttemptComplete  AttemptStatus = "complete"
	AttemptFailed    AttemptStatus = "failed"
	AttemptCancelled AttemptStatus = "cancelled"
)

// Wire returns the published status, refusing a stored value with no
// declared counterpart.
func (s AttemptStatus) Wire() (wire.BriefingAttemptStatus, error) {
	switch s {
	case AttemptIdle:
		return wire.BriefingAttemptStatusIdle, nil
	case AttemptPending:
		return wire.BriefingAttemptStatusPending, nil
	case AttemptComplete:
		return wire.BriefingAttemptStatusComplete, nil
	case AttemptFailed:
		return wire.BriefingAttemptStatusFailed, nil
	case AttemptCancelled:
		return wire.BriefingAttemptStatusCanceled, nil
	default:
		return "", fmt.Errorf("briefing attempt has undeclared status %q", s)
	}
}
