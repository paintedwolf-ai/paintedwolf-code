package fseffect

// PublicationState is an observed transition of the existing replacement door.
// It is independent of command status, review acceptance, and journal settlement.
type PublicationState uint8

const (
	// PublicationNotCommitted includes preparation and all refusals before rename.
	PublicationNotCommitted PublicationState = iota
	// PublicationReplaced means the staged file took the destination name. A later
	// error must preserve recovery intent rather than replay the publication.
	PublicationReplaced
	// PublicationDurable additionally observes successful directory synchronization.
	PublicationDurable
	// PublicationIncomplete means part of the content stands at the destination
	// name of a volume without exclusive renames. The file stays, because
	// another program may have written to it.
	PublicationIncomplete
	// PublicationVerified additionally confirms the committed bytes and digest.
	PublicationVerified
	// PublicationUnknown means the operation modified or staged filesystem state
	// and could not confirm a clean rollback, leaving the entry unsettled.
	PublicationUnknown
)

// Committed reports whether the publication crossed its irreversible rename.
func (s PublicationState) Committed() bool {
	return s >= PublicationReplaced && s <= PublicationVerified
}

// PublicationError carries the observed result when synchronization fails after a rename.
type PublicationError struct {
	Result
	Cause error
}

func (e *PublicationError) Error() string { return e.Cause.Error() }
func (e *PublicationError) Unwrap() error { return e.Cause }

func afterRename(err error) error {
	if err == nil {
		return nil
	}
	return &PublicationError{Result: Result{Publication: PublicationReplaced}, Cause: err}
}
