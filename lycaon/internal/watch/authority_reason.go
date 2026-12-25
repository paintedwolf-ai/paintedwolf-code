package watch

import "errors"

// AuthorityReason names why a watch owner no longer holds the authority its
// matches need. Redacted match evidence carries the reason to the agent, so
// the set is agent-visible vocabulary.
type AuthorityReason string

const (
	AuthorityReasonUnavailable        AuthorityReason = "AUTHORITY_UNAVAILABLE"
	AuthorityReasonOwnerAccessRevoked AuthorityReason = "OWNER_ACCESS_REVOKED"
	AuthorityReasonSourceUnavailable  AuthorityReason = "SOURCE_UNAVAILABLE"
	AuthorityReasonSourceUnchecked    AuthorityReason = "SOURCE_UNCHECKED"
	AuthorityReasonSessionUnavailable AuthorityReason = "SESSION_UNAVAILABLE"
	AuthorityReasonProjectMismatch    AuthorityReason = "PROJECT_MISMATCH"
	AuthorityReasonJobUnavailable     AuthorityReason = "JOB_UNAVAILABLE"
	AuthorityReasonJobMismatch        AuthorityReason = "JOB_MISMATCH"
)

// ErrSourceUnchecked means that the folder an observation rests on cannot be
// checked now. It says nothing about the store or the watch's other conditions.
var ErrSourceUnchecked = errors.New("watch source cannot be checked")

// UncheckedReason is what keeps a watched folder from being checked.
type UncheckedReason string

const (
	UncheckedReasonGit          UncheckedReason = "git_unavailable"
	UncheckedReasonWorkerLayout UncheckedReason = "worker_layout_unreadable"
)

// SourceUncheckedError is an ErrSourceUnchecked with its reason.
type SourceUncheckedError struct {
	Reason UncheckedReason
	Cause  error
}

func (e *SourceUncheckedError) Error() string {
	return ErrSourceUnchecked.Error() + ": " + e.Cause.Error()
}

func (e *SourceUncheckedError) Unwrap() []error { return []error{ErrSourceUnchecked, e.Cause} }
