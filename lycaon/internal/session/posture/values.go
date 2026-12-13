package posture

import (
	"slices"
	"strings"

	"github.com/lycaon/lycaon/pkg/api"
)

// AllSessionPostures is the closed posture enum.
func AllSessionPostures() []api.SessionPosture {
	return []api.SessionPosture{
		api.SessionPostureSpec,
		api.SessionPostureBuild,
		api.SessionPostureOrchestrate,
		api.SessionPostureVet,
	}
}

// Valid reports whether p is a known SessionPosture value.
func Valid(p api.SessionPosture) bool {
	return slices.Contains(AllSessionPostures(), p)
}

// ValidSessionPosture reports whether s is a known SessionPosture value after
// trimming surrounding whitespace.
func ValidSessionPosture(s string) bool {
	return Valid(api.SessionPosture(strings.TrimSpace(s)))
}
