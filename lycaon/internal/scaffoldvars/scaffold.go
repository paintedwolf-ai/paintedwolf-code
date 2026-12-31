// Package scaffoldvars reads pending user input and approval state from workflow scaffold host vars.
package scaffoldvars

import (
	"strings"
	"time"
)

// HasPendingUserInput reports feedback or decision input awaiting the user.
func HasPendingUserInput(vars map[string]any) bool {
	_, ok := PendingFeedbackPhase(vars)
	return ok
}

// PendingFeedbackPhase returns the phase of a pending user_feedback or
// user_decision ask.
func PendingFeedbackPhase(vars map[string]any) (string, bool) {
	if phaseID, ok := pendingBucketPhase(vars, "user_feedback"); ok {
		return phaseID, true
	}
	return pendingBucketPhase(vars, "user_decision")
}

func pendingBucketPhase(vars map[string]any, bucketKey string) (string, bool) {
	bucket, _ := vars[bucketKey].(map[string]any)
	if bucket == nil {
		return "", false
	}
	for phaseID, raw := range bucket {
		entry, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		if pending, _ := entry["pending"].(bool); pending {
			return phaseID, true
		}
	}
	return "", false
}

// HumanApprovalAwaitingSincePath holds when the run entered the phase that asks
// for approval.
const HumanApprovalAwaitingSincePath = "human_approval.awaiting_since"

// HumanApprovalAwaitingSince reports when the run entered the phase that asks
// for approval.
func HumanApprovalAwaitingSince(vars map[string]any) (time.Time, bool) {
	section, field, _ := strings.Cut(HumanApprovalAwaitingSincePath, ".")
	bucket, _ := vars[section].(map[string]any)
	raw := strings.TrimSpace(varString(bucket[field]))
	if raw == "" {
		return time.Time{}, false
	}
	at, err := time.Parse(time.RFC3339Nano, raw)
	return at, err == nil
}

func varString(v any) string {
	s, _ := v.(string)
	return s
}
