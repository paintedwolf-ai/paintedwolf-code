package watch

// Authority reasons name why a watch owner no longer holds the authority its
// matches need. Redacted match evidence carries the reason to the agent, so
// these values are agent-visible vocabulary.
const (
	AuthorityReasonUnavailable        = "AUTHORITY_UNAVAILABLE"
	AuthorityReasonOwnerAccessRevoked = "OWNER_ACCESS_REVOKED"
	AuthorityReasonSourceUnavailable  = "SOURCE_UNAVAILABLE"
	AuthorityReasonSessionUnavailable = "SESSION_UNAVAILABLE"
	AuthorityReasonProjectMismatch    = "PROJECT_MISMATCH"
	AuthorityReasonJobUnavailable     = "JOB_UNAVAILABLE"
	AuthorityReasonJobMismatch        = "JOB_MISMATCH"
)
