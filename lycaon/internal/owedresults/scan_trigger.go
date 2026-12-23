package owedresults

import (
	"fmt"

	"github.com/lycaon/lycaon/pkg/api"
)

// ScanStartsTurn reports whether a finished scan starts a turn by itself. One
// that a person or an agent asked for does; one the host started waits for the
// next opening. A new trigger must take a side here.
func ScanStartsTurn(trigger api.ScanTrigger) (bool, error) {
	switch trigger {
	case api.ScanTriggerManual, api.ScanTriggerScanPack:
		return true, nil
	case api.ScanTriggerLandedChange, api.ScanTriggerPhaseEnter, api.ScanTriggerWriteBurst, api.ScanTriggerAuthorityRefresh:
		return false, nil
	}
	return false, fmt.Errorf("scan trigger %q does not say who asked for the scan", trigger)
}
