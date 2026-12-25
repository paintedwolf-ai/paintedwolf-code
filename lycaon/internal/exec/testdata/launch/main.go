//go:build launchmain

// Command launch runs its arguments through the launch every agent command
// takes, unconfined, so a scheduler test can see what such a program inherits.
package main

import (
	"context"
	"fmt"
	"os"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/exec"
)

func main() {
	if err := run(context.Background(), os.Args[1], os.Args[2:]); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run(ctx context.Context, name string, args []string) error {
	dir, err := os.Getwd()
	if err != nil {
		return fmt.Errorf("find the working directory: %w", err)
	}
	plan := exec.AgentLaunch(exec.LaunchAgentCommand, "scheduler fixture", &confine.Confinement{HostExecution: true}).
		WithPathAuthority(confine.NativeLaunchPaths(dir))
	cmd, cleanup, err := exec.PrepareCommand(ctx, name, args, exec.ExecOpts{Launch: plan, Dir: dir})
	if err != nil {
		return fmt.Errorf("prepare %s: %w", name, err)
	}
	defer cleanup()
	return exec.RunInOwnGroup(ctx, cmd)
}
