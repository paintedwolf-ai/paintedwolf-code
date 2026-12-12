package migrations

// ToolResultPaths restores target lookup for recorded tool observations.
func ToolResultPaths() Step {
	return Step{
		ID: "recorded-tool-result-paths", Source: toolResultPathsImplementation,
		Revision: 4, Apply: migrateToolResultPaths,
	}
}
