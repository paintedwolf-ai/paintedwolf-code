//go:build windows

package confine

import (
	"context"
	"fmt"
)

// helperLaunch: Windows launches without the helper and has neither resource
// limits nor SIGHUP.
const helperLaunch = false

// ChildResourceLimit reports ErrLimitUnsupported: Windows has no per-process
// resource limits.
func ChildResourceLimit(_ context.Context, resource string) (ResourceLimit, error) {
	if _, ok := limitResourceIndex(resource); !ok {
		return ResourceLimit{}, fmt.Errorf("unknown resource %q", resource)
	}
	return ResourceLimit{}, ErrLimitUnsupported
}

// declaredResourceLimits: Windows has no per-process resource limits, so every
// resource is unsupported.
func declaredResourceLimits() map[string]LimitCapability { return map[string]LimitCapability{} }
