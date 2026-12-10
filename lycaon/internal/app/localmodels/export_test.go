package localmodels

import (
	"context"

	"github.com/lycaon/lycaon/internal/configlayout"
)

// StartWith starts with injected platform generation facts.
func StartWith(ctx context.Context, generation configlayout.Generation) Startup {
	return start(ctx, false, generation)
}
