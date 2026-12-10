package posture

import (
	"slices"
	"strings"

	"github.com/lycaon/lycaon/pkg/api"
)

// ValidSessionPosture reports whether s is a known SessionPosture value.
func ValidSessionPosture(s string) bool {
	return slices.Contains(api.AllSessionPostureValues(), api.SessionPosture(strings.TrimSpace(s)))
}
