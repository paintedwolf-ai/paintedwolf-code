package confine

import (
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
)

// ResourceLimit is one per-process limit a launched program starts with, in
// the resource's native unit (bytes, seconds, descriptors or processes).
// Unlimited is math.MaxUint64.
type ResourceLimit struct {
	Resource   string
	Soft, Hard uint64
}

// ProcessAttributes are what the helper sets in its own process immediately
// before it becomes the target, so the target and everything it starts
// inherit them: resource limits, an ignored SIGHUP, and its starting terminal.
type ProcessAttributes struct {
	Limits       []ResourceLimit
	IgnoreHangup bool
	// Terminal is the terminal the command is started on, empty without one.
	// Of the terminals on macOS it may open only this one and its own.
	Terminal string
}

const (
	resourceLimitFlag = "--resource-limit"
	ignoreHangupFlag  = "--ignore-hangup"
)

// LimitCapability is what a platform provides for one per-process resource
// limit. The zero value is unsupported: the platform has no such limit.
type LimitCapability uint8

const (
	// LimitQuery reports the limits a launched program with none set receives.
	LimitQuery LimitCapability = 1 << iota
	// LimitSetSoft starts a launched program with a soft limit up to the hard one.
	LimitSetSoft
	// LimitSetHard starts a launched program with a lowered hard limit.
	LimitSetHard
)

// LimitUnsupported is the capability of a resource the platform does not limit.
const LimitUnsupported LimitCapability = 0

// ErrLimitUnsupported reports a resource limit the platform does not provide.
var ErrLimitUnsupported = errors.New("resource limit unsupported on this platform")

// ResourceLimitCapability reports this platform's declared capability for a
// resource: core, fsize, nofile, stack, cpu, nproc or as.
func ResourceLimitCapability(resource string) LimitCapability {
	return declaredResourceLimits()[resource]
}

// limitResources are the resources a helper can set. Each platform's limit
// table is indexed by this order.
var limitResources = [...]string{"core", "fsize", "nofile", "stack", "cpu", "nproc", "as"}

func limitResourceIndex(resource string) (int, bool) {
	index := slices.Index(limitResources[:], resource)
	return index, index >= 0
}

// arguments renders the attributes as helper flags where launches pass
// through the helper.
func (a ProcessAttributes) arguments() []string {
	if !helperLaunch {
		return nil
	}
	return a.helperFlags()
}

func (a ProcessAttributes) helperFlags() []string {
	var out []string
	for _, limit := range a.Limits {
		out = append(out, resourceLimitFlag, limit.Resource+"="+strconv.FormatUint(limit.Soft, 10)+":"+strconv.FormatUint(limit.Hard, 10))
	}
	if a.IgnoreHangup {
		out = append(out, ignoreHangupFlag)
	}
	return out
}

func parseResourceLimit(value string) (ResourceLimit, error) {
	resource, bounds, ok := strings.Cut(value, "=")
	soft, hard, pair := strings.Cut(bounds, ":")
	if _, known := limitResourceIndex(resource); !ok || !pair || !known {
		return ResourceLimit{}, fmt.Errorf("%s requires RESOURCE=SOFT:HARD, got %q", resourceLimitFlag, value)
	}
	limit := ResourceLimit{Resource: resource}
	var err error
	if limit.Soft, err = strconv.ParseUint(soft, 10, 64); err == nil {
		limit.Hard, err = strconv.ParseUint(hard, 10, 64)
	}
	if err != nil || limit.Soft > limit.Hard {
		return ResourceLimit{}, fmt.Errorf("%s requires SOFT <= HARD, got %q", resourceLimitFlag, value)
	}
	return limit, nil
}
