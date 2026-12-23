package exec

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/testutil"
)

func environmentOf(entries []string) map[string]string {
	out := map[string]string{}
	for _, entry := range entries {
		key, value, _ := strings.Cut(entry, "=")
		out[key] = value
	}
	return out
}

// Every agent command launch (command, verify, program stages, terminals)
// starts from the reduced environment, whatever the caller passed, so no
// caller can forget to drop what the engine inherited.
func TestAgentCommandLaunchDropsTheEngineEnvironment(t *testing.T) {
	t.Setenv("CLAUDE_CODE_MESSAGING_TOKEN", "host-session-token")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "ambient-credential")
	t.Setenv("XDG_CACHE_HOME", "/xdg/cache")
	t.Setenv("USER", "person")
	t.Setenv("JAVA_TOOL_OPTIONS", "-Dambient=untrusted")
	scratch := t.TempDir()
	plan := AgentLaunch(LaunchAgentCommand, "fixture", &confine.Confinement{Workspaces: confine.WorkspaceRoots{SessionScratch: scratch}, Network: confine.NetworkDeny})
	for name, opts := range map[string]ExecOpts{
		"default":           {Launch: plan},
		"explicit inherit":  {Launch: plan, Env: os.Environ()},
		"inline and staged": {Launch: plan, InlineEnv: map[string]string{"PW_INLINE": "inline"}},
	} {
		t.Run(name, func(t *testing.T) {
			cmd := &exec.Cmd{}
			testutil.FailErr(t, "configure agent environment", configureStageCmdEnv(cmd, opts, map[string]string{"PW_STAGE": "stage"}))
			env := environmentOf(cmd.Env)
			for _, key := range []string{"CLAUDE_CODE_MESSAGING_TOKEN", "AWS_SECRET_ACCESS_KEY"} {
				if _, leaked := env[key]; leaked {
					t.Fatalf("%s reached an agent launch: %v", key, cmd.Env)
				}
			}
			if env["XDG_CACHE_HOME"] != "/xdg/cache" || env["USER"] != "person" || env["TMPDIR"] != enginepaths.ProgramTempUnder(scratch) || env["PATH"] == "" || env["PW_STAGE"] != "stage" {
				t.Fatalf("agent launch lost plumbing, boundary or stage entries: %v", cmd.Env)
			}
			if option := env["JAVA_TOOL_OPTIONS"]; !strings.Contains(option, env["TMPDIR"]) || strings.Contains(option, "ambient") {
				t.Fatalf("JVM temp does not use private scratch: %q", option)
			}
			if opts.InlineEnv != nil && env["PW_INLINE"] != "inline" {
				t.Fatalf("agent launch lost the call's export: %v", cmd.Env)
			}
		})
	}
	for _, c := range []*confine.Confinement{nil, {}, {HostExecution: true, Workspaces: confine.WorkspaceRoots{SessionScratch: scratch}}} {
		opts := ExecOpts{Launch: AgentLaunch(LaunchAgentCommand, "fixture", c)}
		env, err := FinalProcessEnvironment(opts, nil)
		testutil.FailErr(t, "configure unconfined or scratchless command", err)
		if _, set := environmentOf(env)["JAVA_TOOL_OPTIONS"]; set {
			t.Fatalf("installed VM options without confined scratch: %v", env)
		}
	}
	host := &exec.Cmd{}
	testutil.FailErr(t, "configure host environment", configureStageCmdEnv(host, ExecOpts{Launch: HostLaunch("maintenance")}, nil))
	if environmentOf(host.Env)["AWS_SECRET_ACCESS_KEY"] != "ambient-credential" {
		t.Fatal("host maintenance launch lost the inherited environment it is defined by")
	}
}

// Discovery (type, which, command -v) builds the same options a launch does.
func TestAgentLaunchOptionsReduceAndRefuseReservedExports(t *testing.T) {
	opts, err := AgentLaunchOptions(LaunchPlan{}, t.TempDir(), []string{"PW_EXPORT=1"}, nil)
	testutil.FailErr(t, "agent launch options", err)
	if !opts.Launch.reduced() || opts.InlineEnv["PW_EXPORT"] != "1" {
		t.Fatalf("lookup options do not match the launch environment: %+v", opts)
	}
	for _, reserved := range []string{"LYCAON_API_TOKEN=x", "PATH=/tmp", "DYLD_INSERT_LIBRARIES=/x", "GIT_DIR=/x"} {
		if _, err := AgentLaunchOptions(LaunchPlan{}, t.TempDir(), []string{reserved}, nil); !errors.Is(err, ErrBlockedEnvKey) {
			t.Errorf("reserved export %s: %v", reserved, err)
		}
	}
	trusted := LaunchPlan{}.WithTrustedEnvironment([]string{"HTTP_PROXY=http://127.0.0.1:18472", "GIT_SSH_COMMAND=/trusted/ssh"})
	if _, err := AgentLaunchOptions(trusted, t.TempDir(), []string{"HTTP_PROXY=http://127.0.0.1:18472", "GIT_SSH_COMMAND=/trusted/ssh"}, nil); err != nil {
		t.Fatalf("trusted host environment rejected: %v", err)
	}
	for _, changed := range []string{"GIT_SSH_COMMAND=/user/ssh"} {
		if _, err := AgentLaunchOptions(trusted, t.TempDir(), []string{changed}, nil); !errors.Is(err, ErrBlockedEnvKey) {
			t.Errorf("changed host entry %s: %v", changed, err)
		}
	}
}

// A child's boundary may add PATH directories its program's base lacks; the
// program's unmodified PATH is still the host's, never an export.
func TestAgentLaunchOptionsKeepTheProgramPathUnderChildPathExtras(t *testing.T) {
	base, err := FinalProcessEnvironment(ExecOpts{Launch: LaunchPlan{}.WithReducedEnvironment()}, nil)
	testutil.FailErr(t, "program base environment", err)
	programPath := environmentOf(base)["PATH"]
	onPath := filepath.SplitList(programPath)[0]
	trusted := LaunchPlan{}.WithTrustedEnvironment(base)
	for name, extra := range map[string][]string{
		"absent":  {t.TempDir()},
		"present": {onPath},
		"partly":  {onPath, t.TempDir()},
	} {
		opts, err := AgentLaunchOptions(trusted, t.TempDir(), []string{"PATH=" + programPath}, extra)
		if err != nil {
			t.Fatalf("%s: program PATH refused: %v", name, err)
		}
		final, err := FinalProcessEnvironment(opts, nil)
		testutil.FailErr(t, name+" final environment", err)
		for _, dir := range extra {
			if !slices.Contains(filepath.SplitList(environmentOf(final)["PATH"]), dir) {
				t.Errorf("%s: child PATH %q lacks %s", name, environmentOf(final)["PATH"], dir)
			}
		}
	}
	if _, err := AgentLaunchOptions(trusted, t.TempDir(), []string{"PATH=" + programPath + string(filepath.ListSeparator) + "/exported"}, []string{t.TempDir()}); !errors.Is(err, ErrBlockedEnvKey) {
		t.Fatalf("exported PATH accepted: %v", err)
	}
}

func TestAgentCommandPlanStatesItsReducedEnvironment(t *testing.T) {
	if plan := AgentLaunch(LaunchAgentCommand, "fixture", nil); plan.Environment != EnvironmentReduced {
		t.Fatalf("agent command plan environment %q", plan.Environment)
	}
	if plan := AgentLaunch(LaunchLocalMCP, "fixture", nil); plan.Environment != EnvironmentInherited {
		t.Fatalf("local MCP plan gained a reduced environment it builds itself: %q", plan.Environment)
	}
}

// A service's client variable applies unless the program exported its own.
func TestServiceEnvYieldsToTheProgramsExport(t *testing.T) {
	opts := ExecOpts{Launch: LaunchPlan{}.WithReducedEnvironment(), ServiceEnv: []string{"ENGINE_HOST=unix:///reviewed.sock", "OTHER_HOST=unix:///other.sock"}}
	env, err := FinalProcessEnvironment(opts, nil)
	testutil.FailErr(t, "service environment", err)
	if got := environmentOf(env); got["ENGINE_HOST"] != "unix:///reviewed.sock" || got["OTHER_HOST"] != "unix:///other.sock" {
		t.Fatalf("service variables missing: %v", got)
	}
	opts.InlineEnv = map[string]string{"ENGINE_HOST": "unix:///chosen.sock"}
	env, err = FinalProcessEnvironment(opts, nil)
	testutil.FailErr(t, "exported environment", err)
	if got := environmentOf(env); got["ENGINE_HOST"] != "unix:///chosen.sock" || got["OTHER_HOST"] != "unix:///other.sock" {
		t.Fatalf("program export did not win: %v", got)
	}
}

// A service's client variable replaces a launch default of the same name, so
// a program reading the first match sees the service's value.
func TestServiceEnvReplacesTheLaunchDefault(t *testing.T) {
	opts := ExecOpts{Launch: LaunchPlan{}.WithReducedEnvironment().WithExtraEnv("GOCACHE=/cache/go-build"), ServiceEnv: []string{"GOCACHE=/scratch/go-build"}}
	env, err := FinalProcessEnvironment(opts, nil)
	testutil.FailErr(t, "service environment", err)
	var values []string
	for _, entry := range env {
		if value, ok := strings.CutPrefix(entry, "GOCACHE="); ok {
			values = append(values, value)
		}
	}
	if !slices.Equal(values, []string{"/scratch/go-build"}) {
		t.Fatalf("GOCACHE entries %q, want only the service value", values)
	}
}
