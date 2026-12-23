package scan

import "github.com/lycaon/lycaon/pkg/api"

// ProactiveTrigger reports whether a trigger starts work no one is waiting on.
// It names every trigger, so a new one fails the exhaustive lint.
func ProactiveTrigger(trigger api.ScanTrigger) bool {
	switch trigger {
	case api.ScanTriggerWriteBurst, api.ScanTriggerAuthorityRefresh:
		return true
	case api.ScanTriggerLandedChange, api.ScanTriggerPhaseEnter, api.ScanTriggerManual, api.ScanTriggerScanPack:
	}
	return false
}
