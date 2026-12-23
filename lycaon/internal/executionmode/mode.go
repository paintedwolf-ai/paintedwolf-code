// Package executionmode names the steady modes in which a coordinator can
// render prompt units. Workflow overrides select a narrower set of modes.
package executionmode

const (
	Investigate = "investigate"
	Orchestrate = "orchestrate"
	Wrapup      = "wrapup"
)

// Known reports whether value is a concrete mode, excluding unset and
// instructions to derive the mode from state.
func Known(value string) bool {
	switch value {
	case Investigate, Orchestrate, Wrapup:
		return true
	}
	return false
}
