package gitrepo

// PrivateMetadataDirs returns the initial layout for a sanitized working copy.
func PrivateMetadataDirs() []string {
	return []string{"refs/heads", "refs/tags", "objects/info", "objects/pack", "info", "logs"}
}

// BorrowingMetadataDirs returns the bare layout for a temporary repository
// that reads from alternate object stores.
func BorrowingMetadataDirs() []string {
	return []string{"objects/info", "objects/pack", "refs"}
}
