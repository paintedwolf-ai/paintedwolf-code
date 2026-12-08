package migrations

var toolResultPathsSource = Baseline{Revision: 3, Shape: "c0280798481d97c01e3ddf30812db8b6c28db69520cd8b33b88642ddb03d18a2"}

// ToolResultPaths restores target lookup for recorded tool observations.
func ToolResultPaths() Step {
	return Step{
		ID: "recorded-tool-result-paths", Source: toolResultPathsImplementation,
		From: toolResultPathsSource, To: manifestLayoutSource, Apply: migrateToolResultPaths,
	}
}
