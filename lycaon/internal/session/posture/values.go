package posture

import (
	"slices"
	"strings"

	"github.com/lycaon/lycaon/pkg/api"
)

// Valid reports whether p is a known SessionPosture value.
func Valid(p api.SessionPosture) bool {
	return slices.Contains(api.AllSessionPostureValues(), p)
}

// AllSessionPostures returns the closed posture enum from generated API values.
func AllSessionPostures() []api.SessionPosture {
	return api.AllSessionPostureValues()
}

// Valid reports whether p is a known SessionPosture value.
func Valid(p api.SessionPosture) bool {
	return slices.Contains(api.AllSessionPostureValues(), p)
}

// ValidSessionPosture reports whether s is a known SessionPosture value after
// trimming surrounding whitespace.
func ValidSessionPosture(s string) bool {
	return Valid(api.SessionPosture(strings.TrimSpace(s)))
}
