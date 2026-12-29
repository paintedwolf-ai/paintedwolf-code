//go:build !darwin && !linux

package confine_test

import (
	"testing"

	"github.com/lycaon/lycaon/internal/confine"
)

func verifyPlatformHostCapabilities(t *testing.T, _ string, _ confine.Confinement, _ string) {
	t.Helper()
}
