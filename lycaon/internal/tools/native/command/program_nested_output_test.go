package command_test

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/exec"
	"github.com/lycaon/lycaon/internal/git"
	"github.com/lycaon/lycaon/internal/hostos"
	"github.com/lycaon/lycaon/internal/programtest"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/gittest"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native/command"
	"github.com/lycaon/lycaon/internal/tools/native/gitcmd"
	"github.com/lycaon/lycaon/internal/tools/native/hostenv"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
)

func nestedOutputFixture(t *testing.T, bisect bool) *programtest.Fixture {
	t.Helper()
	var options programtest.Options
	if bisect {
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
				return command.NativePrepared{Command: p.Command, Review: p.Review, Invoke: p.InvokeOwner}, nil
			}}}
		}
	}
	f := programtest.New(t, options)
	env, err := hostenv.NewOwners(hostos.Host{}, time.Now, f.Runtime.Boundary)
	testutil.FailErr(t, "environment commands", err)
	f.Runtime.Builtins = func(tc tools.ToolContext, bindings command.NativeBindings) map[string]commandprogram.OperationDispatcher {
		return env.Builtins(tc, bindings)
	}
	return f
}

// Check a single level before trying deeper calls. If a write still holds
// dispatch state, a second level would lock itself out on the same write.
func checkNestedDestination(t *testing.T, f *programtest.Fixture, leaf string, refuse bool) {
	t.Helper()
	builtins := f.Runtime.Builtins
	defer func() { f.Runtime.Builtins = builtins }()
	var once sync.Once
	var called, available, recorded bool
	f.Runtime.Builtins = func(tc tools.ToolContext, bindings command.NativeBindings) map[string]commandprogram.OperationDispatcher {
		commands := builtins(tc, bindings)
		commands["env"] = command.DuringNestedWrite(commands["env"], func(d *command.ProgramDispatcher, ctx context.Context, parent commandprogram.OperationRequest) {
			once.Do(func() {
				called, available = true, d.DispatchAvailable()
				if available && refuse {
					done := make(chan bool)
					go func() { done <- d.RecordSiblingRefusal(ctx, parent) }()
					recorded = <-done
				}
			})
		})
		return commands
	}
	raw, err := f.Call(t, t.Context(), "env "+leaf)
	testutil.FailErr(t, "single nested write", err)
	if !called || !available || (refuse && !recorded) {
		t.Fatalf("env %s: wrote=%t dispatcher available=%t sibling refused=%t result=%s", leaf, called, available, recorded, raw)
	}
}

func TestNestedWriteAllowsSiblingRefusal(t *testing.T) {
	checkNestedDestination(t, nestedOutputFixture(t, false), "date +witness", true)
}

func TestNestedCommandDestinations(t *testing.T) {
	const bisect = "git bisect run"
	for _, prefix := range []string{
		"env timeout 0", "timeout 0 nohup", "nohup env",
		bisect + " env", "env " + bisect,
		"env nohup timeout 0", "timeout 0 env nohup", "nohup timeout 0 env",
		bisect + " timeout 0 nohup", "nohup " + bisect + " env", "timeout 0 env " + bisect,
	} {
		for _, leaf := range []struct{ name, command, want string }{
			{"stdout", "date +witness", "witness\n"},
			{"stderr", "date -d foo", "date: invalid date 'foo'\n"},
		} {
			t.Run(prefix+"/"+leaf.name, func(t *testing.T) {
				gitCheck := strings.Contains(prefix, bisect)
				f := nestedOutputFixture(t, gitCheck)
				checkNestedDestination(t, f, leaf.command, false)
				source := prefix + " " + leaf.command
				if gitCheck {
					source = "git bisect start HEAD HEAD~2 && " + source
				}
				raw, err := f.Call(t, t.Context(), source)
				testutil.FailErr(t, source, err)
				out := decodeOutcome(t, raw)
				got, status := out.Stdout, 0
				if leaf.name == "stderr" {
					got = out.Stderr
					if !gitCheck {
						status = 1
					}
				}
				if out.Refusal != nil || out.Status != status || strings.Count("\n"+got, "\n"+leaf.want) != 1 {
					t.Fatalf("%s: want line %q and status %d, got %s", source, leaf.want, status, raw)
				}
			})
		}
	}
}
