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

// ValidSessionPosture reports whether s is a known SessionPosture value after
// trimming surrounding whitespace.
func ValidSessionPosture(s string) bool {
	return Valid(api.SessionPosture(strings.TrimSpace(s)))
}
