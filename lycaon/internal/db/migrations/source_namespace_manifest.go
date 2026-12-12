package migrations

// SourceNamespace preserves shipped history while adding directory identities and review assignments.
func SourceNamespace() Step {
	source := append(append(append(append([]byte{}, namespaceImplementation...), namespaceSchema...), namespaceProjection...), reviewAssignmentsMigration...)
	source = append(source, recoveryRetentionMigration...)
	return Step{
		ID:       "source-directory-identity",
		Source:   source,
		Revision: 2,
		Apply:    migrateSourceNamespace,
		Validate: validateSourceNamespace,
		// Reconstruction stays in the main SQLite database and uses its work reservation.
		ScratchBytes: 0,
	}
}
