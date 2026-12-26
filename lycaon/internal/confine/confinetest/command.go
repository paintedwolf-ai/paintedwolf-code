package confinetest

import (
	"context"
	"os"
	"os/exec"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/sandboxmark"
)

// Command prepares a fixture process with the environment every confined
// command gets, without a host launch attribution mark.
func Command(ctx context.Context, self, name string, args []string, c confine.Confinement) (*exec.Cmd, func(), error) {
	cmd, cleanup, err := confine.CommandWithLaunchMark(ctx, self, name, args, c, sandboxmark.Launch{})
	if err == nil {
		cmd.Env = confine.ProcessEnvironment(os.Environ(), c)
	}
	return cmd, cleanup, err
}
