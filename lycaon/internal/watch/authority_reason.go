package watch

import "fmt"

// AuthorityReason names why a watch owner no longer holds the authority its
// matches or runs need. Redacted match evidence carries the reason to the
// agent, so the set is agent-visible vocabulary.
type AuthorityReason string

const (
	AuthorityReasonUnavailable        AuthorityReason = "AUTHORITY_UNAVAILABLE"
	AuthorityReasonOwnerAccessRevoked AuthorityReason = "OWNER_ACCESS_REVOKED"
	AuthorityReasonSourceUnavailable  AuthorityReason = "SOURCE_UNAVAILABLE"
	AuthorityReasonTargetUnavailable  AuthorityReason = "TARGET_UNAVAILABLE"
	AuthorityReasonSessionUnavailable AuthorityReason = "SESSION_UNAVAILABLE"
	AuthorityReasonProjectMismatch    AuthorityReason = "PROJECT_MISMATCH"
	AuthorityReasonJobUnavailable     AuthorityReason = "JOB_UNAVAILABLE"
	AuthorityReasonJobMismatch        AuthorityReason = "JOB_MISMATCH"
)

// standingSuspension is how a standing watch records an authority loss: the
// state it enters, the notice it raises and its wire state_reason.
func standingSuspension(reason AuthorityReason) (state State, notice, stateReason string, err error) {
	switch reason {
	case AuthorityReasonOwnerAccessRevoked:
		return StateDisabled, NoticeStandingWatchDisabled, "owner_access_revoked", nil
	case AuthorityReasonSourceUnavailable:
		return StatePaused, NoticeStandingWatchPaused, "source_unavailable", nil
	case AuthorityReasonTargetUnavailable:
		return StatePaused, NoticeStandingWatchPaused, "target_unavailable", nil
	default:
		return "", "", "", fmt.Errorf("no standing watch suspension for authority reason %q", reason)
	}
}
