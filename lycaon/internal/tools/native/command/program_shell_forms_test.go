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

func TestProgramEntryEvalUsesCurrentShellAndAdmission(t *testing.T) {
	f := newProgramFixture(t)
	out, err := f.call(t, t.Context(), `value=alpha; eval 'printf "%s\\n" "$value"'`)
	testutil.FailErr(t, "run eval in current shell", err)
	got := decodeOutcome(t, out)
	if got.Status != 0 || got.Stdout != "alpha\n" {
		t.Fatalf("eval outcome: %+v", got)
	}
}

func TestProgramEntryPsReportsObservedColumns(t *testing.T) {
	f := newProgramFixture(t)
	out, err := f.call(t, t.Context(), `external -- /bin/sleep 30 & p=$!; ps -p "$p" -o pcpu,pmem,vsz,rss,tty,stat,start,time; s=$?; kill "$p"; wait "$p"; exit $s`)
	testutil.FailErr(t, "inspect process columns", err)
	got := decodeOutcome(t, out)
	if got.Status != 0 {
		t.Fatalf("ps outcome: %+v", got)
	}
	lines := strings.Split(strings.TrimSpace(got.Stdout), "\n")
	if len(lines) != 2 {
		t.Fatalf("ps rows: %q", got.Stdout)
	}
	columns := strings.Fields(lines[1])
	if len(columns) != 8 {
		t.Fatalf("ps columns: %q", lines[1])
	}
	for i, column := range columns {
		if column == "-" {
			t.Fatalf("ps column %d missing an observable value: %q", i, lines[1])
		}
	}
}

func TestProgramEntryJobsLongAndPsUseNumericBackgroundPID(t *testing.T) {
	f := newProgramFixture(t)
	out, err := f.call(t, t.Context(), `external -- /bin/sleep 30 & pid=$!; jobs -l; ps -p "$pid" -o pid=; kill "$pid"; wait "$pid"`)
	testutil.FailErr(t, "inspect background process", err)
	got := decodeOutcome(t, out)
	if got.Status != 143 || !strings.Contains(got.Stdout, "[1] ") {
		t.Fatalf("background process outcome: %+v", got)
	}
	lines := strings.Split(strings.TrimSpace(got.Stdout), "\n")
	if len(lines) < 2 {
		t.Fatalf("missing jobs or ps output: %q", got.Stdout)
	}
	fields := strings.Fields(lines[0])
	if len(fields) < 3 || fields[1] != strings.TrimSpace(lines[1]) {
		t.Fatalf("jobs and ps disagree on PID: %q", got.Stdout)
	}
}

func TestProgramEntryReadPrefixIFSDoesNotPersist(t *testing.T) {
	f := newProgramFixture(t)
	out, err := f.call(t, t.Context(), "IFS= read -r line <<'EOF'\n  alpha beta  \nEOF\nprintf '<%s>|<%s>\\n' \"$line\" \"$IFS\"")
	testutil.FailErr(t, "read with prefix IFS", err)
	got := decodeOutcome(t, out)
	if got.Status != 0 || !strings.HasPrefix(got.Stdout, "<  alpha beta  >|") {
		t.Fatalf("read prefix outcome: %+v", got)
	}
}

func TestProgramEntryReadPrefixIFSRetainsEmptyFields(t *testing.T) {
	f := newProgramFixture(t)
	out, err := f.call(t, t.Context(), "IFS=: read -r first second <<'EOF'\n:alpha\nEOF\nprintf '<%s>|<%s>\\n' \"$first\" \"$second\"")
	testutil.FailErr(t, "read with non-whitespace IFS", err)
	got := decodeOutcome(t, out)
	if got.Status != 0 || got.Stdout != "<>|<alpha>\n" {
		t.Fatalf("read fields: %+v", got)
	}
}

func TestProgramEntryMissingExternalUsesShellStatus(t *testing.T) {
	f := newProgramFixture(t)
	out, err := f.call(t, t.Context(), "portable-command-missing-executable")
	testutil.FailErr(t, "run missing program", err)
	got := decodeOutcome(t, out)
	if got.Status != 127 || !strings.Contains(got.Stderr, "bash: portable-command-missing-executable: command not found") {
		t.Fatalf("missing program outcome: %+v", got)
	}
}

func TestProgramEntryPipeStatusReportsClosedProducer(t *testing.T) {
	f := newProgramFixture(t)
	out, err := f.call(t, t.Context(), `yes | head -1; printf '%s\n' "${PIPESTATUS[*]}"`)
	testutil.FailErr(t, "run closed-reader pipeline", err)
	got := decodeOutcome(t, out)
	if got.Status != 0 || got.Stdout != "y\n141 0\n" {
		t.Fatalf("pipeline status outcome: %+v", got)
	}
}

func TestProgramEntryDefaultIFSAndScopedPrefix(t *testing.T) {
	f := newProgramFixture(t)
	out, err := f.call(t, t.Context(), `printf 'a,b\n' | { IFS=, read -r x y; printf '%s/%s\n' "$x" "$y"; printf 'ifs:%s\n' "${#IFS}"; }; printf '[%s]\n' "$IFS"`)
	testutil.FailErr(t, "read with a prefix IFS", err)
	got := decodeOutcome(t, out)
	if got.Status != 0 || got.Stdout != "a/b\nifs:3\n[ \t\n]\n" {
		t.Fatalf("default IFS outcome: %+v", got)
	}
}

func TestProgramEntryEvalSyntaxRefusalWritesShellLine(t *testing.T) {
	f := newProgramFixture(t)
	out, err := f.call(t, t.Context(), `printf 'before\n'; eval 'if'`)
	testutil.FailErr(t, "run invalid eval source", err)
	got := decodeOutcome(t, out)
	if got.Refusal == nil || got.Refusal.Code != "COMMAND_SYNTAX_INVALID" || got.Status != 2 || got.Stdout != "before\n" {
		t.Fatalf("eval refusal outcome: %+v", got)
	}
	if !strings.HasPrefix(got.Stderr, "eval: line 1: ") || !strings.HasSuffix(got.Stderr, " [COMMAND_SYNTAX_INVALID]\n") || !strings.Contains(got.Stderr, "if") || strings.Contains(got.Stderr, "encoding") {
		t.Fatalf("shell parser diagnostic lost attribution or cause: %q", got.Stderr)
	}
}

func TestProgramEntryKilledJobsSettleTheProgram(t *testing.T) {
	f := newProgramFixture(t)
	out, err := f.call(t, t.Context(), `sleep 30 & p=$!; kill "$p"; wait "$p"; printf 'pid:%s\n' "$?"; sleep 30 & kill %1; wait %1; printf 'job:%s\n' "$?"`)
	testutil.FailErr(t, "kill and wait jobs", err)
	got := decodeOutcome(t, out)
	if got.Status != 0 || got.Stdout != "pid:143\njob:143\n" || got.State != "completed" {
		t.Fatalf("killed jobs outcome: %+v", got)
	}
}

// A native producer ended by its reader settles as SIGPIPE in PIPESTATUS, and
// the pipeline itself succeeds.
func TestProgramEntryPsClosedByItsReaderSucceeds(t *testing.T) {
	f := newProgramFixture(t)
	out, err := f.call(t, t.Context(), `ps aux | true; printf '%s %s\n' "$?" "${PIPESTATUS[*]}"`)
	testutil.FailErr(t, "run ps into a closed reader", err)
	got := decodeOutcome(t, out)
	if got.Status != 0 || got.Stdout != "0 141 0\n" {
		t.Fatalf("closed ps pipeline outcome: %+v", got)
	}
}

func nestedOutputFixture(t *testing.T, bisect bool) *programtest.Fixture {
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
				return command.NativePrepared{Command: p.Command, Review: p.Review, Invoke: p.InvokeOwner}, nil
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

// Check a single level before trying deeper calls. If a write still holds
// dispatch state, a second level would lock itself out on the same write.
func checkNestedDestination(t *testing.T, f *programtest.Fixture, leaf string, refuse bool) {
	t.Helper()
	compose := f.Runtime.Owners
	defer func() { f.Runtime.Owners = compose }()
	var once sync.Once
	var called, available, recorded bool
	f.Runtime.Owners = func(tc tools.ToolContext, paths *projectpaths.ProgramPaths, memory *toolcontract.ProgramMemory, admission tooloutput.SpillAdmission) (command.ProgramOwners, error) {
		owners, err := compose(tc, paths, memory, admission)
		bind := owners.Builtins
		owners.Builtins = func(ports command.BuiltinPorts) (map[string]commandprogram.OperationDispatcher, func(), error) {
			commands, release, err := bind(ports)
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
			return commands, release, err
		}
		return owners, err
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

func TestProgramEntryRefusesCompetingBindingsBeforeRecording(t *testing.T) {
	for _, name := range []string{"timeout", "sleep", "env", "date"} {
		t.Run(name, func(t *testing.T) {
			f := nestedOutputFixture(t, false)
			compose := f.Runtime.Owners
			f.Runtime.Owners = func(tc tools.ToolContext, paths *projectpaths.ProgramPaths, memory *toolcontract.ProgramMemory, admission tooloutput.SpillAdmission) (command.ProgramOwners, error) {
				owners, err := compose(tc, paths, memory, admission)
				if err != nil {
					return command.ProgramOwners{}, err
				}
				owners.Natives[name] = firstLineOperation()
				return owners, nil
			}
			_, err := f.Call(t, t.Context(), "true")
			if rows := f.Programs(t); err == nil || len(rows) != 0 {
				t.Fatalf("competing %s binding: err=%v program receipts=%v", name, err, rows)
			}
		})
	}
}
