package testfixture

import (
	"testing"

	"github.com/lycaon/lycaon/internal/bgprocess"
	"github.com/lycaon/lycaon/internal/captureprojection"
	"github.com/lycaon/lycaon/internal/secretmatch"
)

// BackgroundRegistry holds background processes whose output is screened as in the host.
func BackgroundRegistry(t *testing.T) *bgprocess.Registry {
	t.Helper()
	registry := bgprocess.NewRegistry(bgprocess.DefaultConfig(), bgprocess.Hooks{})
	registry.Output.SetCaptureProjector(captureprojection.New(&secretmatch.Matcher{}, nil))
	return registry
}
