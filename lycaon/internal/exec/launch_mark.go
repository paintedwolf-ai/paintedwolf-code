package exec

import (
	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/sandboxmark"
)

func prepareLaunchMark(kind LaunchKind, boundary confine.Confinement) (sandboxmark.Launch, error) {
	if kind != LaunchAgentCommand || boundary.HostExecution {
		return sandboxmark.Launch{}, nil
	}
	return sandboxmark.NewLaunch()
}
