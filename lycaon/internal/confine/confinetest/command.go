package confinetest

import (
	"context"
	"os/exec"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/sandboxmark"
)

// Command runs a fixture process without a host launch attribution mark.
func Command(ctx context.Context, self, name string, args []string, c confine.Confinement) (*exec.Cmd, func(), error) {
	return confine.CommandWithLaunchMark(ctx, self, name, args, c, sandboxmark.Launch{})
}
