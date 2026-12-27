// Package nested composes environment and Git commands for execution tests.
package nested

import (
	"context"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/exec"
	"github.com/lycaon/lycaon/internal/git"
	"github.com/lycaon/lycaon/internal/hostos"
	"github.com/lycaon/lycaon/internal/programtest"
	gittestsetup "github.com/lycaon/lycaon/internal/testsetup/git"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/gittest"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/tooloutput"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native/command"
	"github.com/lycaon/lycaon/internal/tools/native/gitcmd"
	"github.com/lycaon/lycaon/internal/tools/native/hostenv"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
)

// New binds the environment utilities to each frame and optionally seeds a bisect range.
func New(t *testing.T, bisect bool) *programtest.Fixture {
	t.Helper()
	var options programtest.Options
	if bisect {
		gittestsetup.Enable()
		owners, err := gitcmd.NewOwners(git.NewManager())
		testutil.FailErr(t, "prepare bisect", err)
		owners.Launch = func(context.Context, tools.ToolContext, string, string, []confine.HostService) (exec.LaunchPlan, func(context.Context, tools.AgentLaunchOutcome), error) {
			return exec.HostLaunch("git"), func(context.Context, tools.AgentLaunchOutcome) {}, nil
		}
		options.Natives = func(dir string) map[string]command.NativeOperation {
			gittest.Init(t, dir)
			for _, message := range []string{"first", "middle", "last"} {
				gittest.Run(t, dir, "commit", "--allow-empty", "-m", message)
			}
			return map[string]command.NativeOperation{"git": {Prepare: func(_ context.Context, paths *projectpaths.ProgramPaths, _ commandprogram.Dispatch, request commandprogram.OperationRequest) (command.NativePrepared, error) {
				p, err := owners.PrepareGit(paths, nil, request)
				if err != nil {
					return command.NativePrepared{}, err
				}
				return command.NativePrepared{Command: p.Command, Mode: p.Mode, Review: p.Review, Invoke: p.InvokeOwner}, nil
			}}}
		}
	}
	f := programtest.New(t, options)
	env, err := hostenv.NewOwners(hostos.Host{}, time.Now, f.Runtime.Boundary)
	testutil.FailErr(t, "environment commands", err)
	compose := f.Runtime.Owners
	f.Runtime.Owners = func(tc tools.ToolContext, paths *projectpaths.ProgramPaths, memory *toolcontract.ProgramMemory, admission tooloutput.SpillAdmission) (command.ProgramOwners, error) {
		owners, err := compose(tc, paths, memory, admission)
		owners.Builtins = func(ports command.BuiltinPorts) (map[string]commandprogram.OperationDispatcher, func(), error) {
			return env.Builtins(ports.ToolContext, ports.Bindings), nil, nil
		}
		return owners, err
	}
	return f
}
