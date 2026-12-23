package platform

import (
	"runtime"

	"github.com/lycaon/lycaon/pkg/api"
)

// BoardHost returns stable sidecar host facts for pack board orientation.
func BoardHost(execTarget api.ExecutionTarget) *api.BoardHostSlice {
	target, err := api.ResolveExecutionTarget(execTarget)
	if err != nil {
		return nil
	}
	return &api.BoardHostSlice{
		OS:              runtime.GOOS,
		Arch:            runtime.GOARCH,
		ExecutionTarget: target,
		Shell:           true,
	}
}
