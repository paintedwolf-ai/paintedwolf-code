package runstate

// VerdictOperationStatus is the journal state of one submitted verdict.
type VerdictOperationStatus string

const (
	VerdictOperationPrepared        VerdictOperationStatus = "prepared"
	VerdictOperationEvidenceApplied VerdictOperationStatus = "evidence_applied"
	VerdictOperationCommitted       VerdictOperationStatus = "committed"
	VerdictOperationDiverged        VerdictOperationStatus = "diverged"
)

// Pending reports an operation that has not committed or diverged.
func (s VerdictOperationStatus) Pending() bool {
	return s == VerdictOperationPrepared || s == VerdictOperationEvidenceApplied
}
