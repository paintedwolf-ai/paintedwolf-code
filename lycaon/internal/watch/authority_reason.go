package watch

// AuthorityReason names why a watch owner no longer holds the authority its
// matches need. Redacted match evidence carries the reason to the agent, so
// the set is agent-visible vocabulary.
type AuthorityReason string

const (
	AuthorityReasonUnavailable        AuthorityReason = "AUTHORITY_UNAVAILABLE"
	AuthorityReasonOwnerAccessRevoked AuthorityReason = "OWNER_ACCESS_REVOKED"
	AuthorityReasonSourceUnavailable  AuthorityReason = "SOURCE_UNAVAILABLE"
	AuthorityReasonSessionUnavailable AuthorityReason = "SESSION_UNAVAILABLE"
	AuthorityReasonProjectMismatch    AuthorityReason = "PROJECT_MISMATCH"
	AuthorityReasonJobUnavailable     AuthorityReason = "JOB_UNAVAILABLE"
	AuthorityReasonJobMismatch        AuthorityReason = "JOB_MISMATCH"
)
