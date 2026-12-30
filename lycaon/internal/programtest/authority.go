package programtest

import (
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/toolexecution"
	"github.com/lycaon/lycaon/internal/toolprofiles"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native/command"
)

// Authority is a program runtime that only answers what boundary's profiles may
// do. A command tool that takes a capture needs no more of it.
func Authority(boundary *sandbox.Boundary, profile string) *command.ProgramRuntime {
	return &command.ProgramRuntime{Executor: toolexecution.NewExecutor(
		toolprofiles.NewProfilePolicyEngine(boundary), tools.NewDefaultRegistry(), profile)}
}
