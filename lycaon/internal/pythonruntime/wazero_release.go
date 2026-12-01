//go:build paintedwolf_release

package pythonruntime

import (
	"context"
	"fmt"
)

func newReferenceRuntime(_ context.Context, cfg RuntimeConfig) (Runtime, error) {
	return nil, fmt.Errorf("portable Python backend %q is unavailable in release builds", cfg.Backend)
}
