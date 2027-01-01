//go:build !race

package helperprocess

// Environment returns the environment of a helper process that is given env.
func Environment(env []string) []string { return env }
