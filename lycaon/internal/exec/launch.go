package exec

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/osprocess"
	"github.com/lycaon/lycaon/internal/toolchain"
)

// LaunchKind identifies process purpose.
type LaunchKind string

const (
	LaunchHostInternal    LaunchKind = "host_internal"
	LaunchAgentCommand    LaunchKind = "agent_command"
	LaunchBundledScanner  LaunchKind = "bundled_scanner"
	LaunchExternalScanner LaunchKind = "external_scanner"
	LaunchManagedBrowser  LaunchKind = "managed_browser"
	LaunchLocalMCP        LaunchKind = "local_mcp"
	LaunchDocumentCore    LaunchKind = "document_core"
	LaunchOCREngine       LaunchKind = "ocr_engine"
)

// LaunchPlan carries mandatory process authority and attribution.
type LaunchPlan struct {
	// PrepareStage verifies a stage immediately before the native helper releases its target.
	// The returned acknowledgement runs only after the target exec is confirmed.
	PrepareStage func(context.Context, int) (confine.ProcessDelivery, error)
	// BeginWriteAccess observes the interval when a target could first write.
	// Its result is called once, with false only if the target never started.
	BeginWriteAccess func(*confine.Confinement) func(mayHaveRun bool)
	Kind             LaunchKind
	Subject          string
	Confinement      *confine.Confinement
	ActionLease      *confine.ActionLease
	Environment      EnvironmentMode
	ExtraEnv         []string
	// ManagedGitSSHSocket selects the per-launch SSH helper service in proxy-only Git launches.
	ManagedGitSSHSocket string
	// TrustedEnvironment is the program's host-built starting environment.
	// AgentLaunchOptions uses it to distinguish host plumbing from exports.
	TrustedEnvironment []string
	PathAuthority      confine.LaunchPaths
	InputLimits        confine.LaunchVectorLimits
	CurrentAuthority   func(context.Context) error
	// RecordStart durably names each started process while the launch helper still holds it, before
	// its target runs. A failure kills the process, so nothing runs unrecorded.
	RecordStart func(osprocess.Incarnation) error
}

var viewProcessRecorders atomic.Pointer[func(dir string) func(osprocess.Incarnation) error]

// SetViewProcessRecorder installs the lookup naming the recorder for a working directory inside a
// worker's view, so every process started there is recorded whatever launched it.
func SetViewProcessRecorder(lookup func(dir string) func(osprocess.Incarnation) error) {
	viewProcessRecorders.Store(&lookup)
}

// startRecorder is the plan's own recorder, or the one for the view holding the working directory.
func (p LaunchPlan) startRecorder(dir string) func(osprocess.Incarnation) error {
	if p.RecordStart != nil || dir == "" {
		return p.RecordStart
	}
	if lookup := viewProcessRecorders.Load(); lookup != nil {
		return (*lookup)(dir)
	}
	return nil
}

func (p LaunchPlan) WithTrustedEnvironment(entries []string) LaunchPlan {
	p.TrustedEnvironment = append([]string(nil), entries...)
	return p
}

// EnvironmentMode selects the process environment.
type EnvironmentMode string

const (
	EnvironmentInherited EnvironmentMode = ""
	EnvironmentReduced   EnvironmentMode = "reduced"
)

// reduced reports whether the launch starts from process plumbing rather than
// the engine's environment. An agent command always does: the engine inherits
// whatever launched it, including another program's session credentials, and
// none of that is the agent's to read.
func (p LaunchPlan) reduced() bool {
	return p.Environment == EnvironmentReduced || p.Kind == LaunchAgentCommand
}

// WithPathAuthority binds the current invocation's existing path authority.
func (p LaunchPlan) WithPathAuthority(paths confine.LaunchPaths) LaunchPlan {
	p.PathAuthority = paths
	return p
}

// WithReducedEnvironment removes ambient credentials.
func (p LaunchPlan) WithReducedEnvironment() LaunchPlan {
	p.Environment = EnvironmentReduced
	return p
}

// WithExtraEnv appends explicit environment variables to the launch plan.
func (p LaunchPlan) WithExtraEnv(entries ...string) LaunchPlan {
	p.ExtraEnv = append(append([]string(nil), p.ExtraEnv...), entries...)
	return p
}

// WithManagedGitSSHSocket binds the final Git SSH overlay to a per-launch service socket.
func (p LaunchPlan) WithManagedGitSSHSocket(socket string) LaunchPlan {
	p.ManagedGitSSHSocket = strings.TrimSpace(socket)
	return p
}

// leavesPrograms reports a command that a person let run without the sandbox. What
// it starts belongs to that person's computer, as if it had been typed in a
// terminal: once the command has ended by itself, it goes on.
func (p LaunchPlan) leavesPrograms() bool {
	return p.Confinement != nil && p.Confinement.HostExecution
}

// HostLaunch identifies a host-managed maintenance process.
func HostLaunch(subject string) LaunchPlan {
	return LaunchPlan{Kind: LaunchHostInternal, Subject: strings.TrimSpace(subject)}
}

// ExternalScannerLaunch starts a user-installed scanner CLI.
func ExternalScannerLaunch(subject string) LaunchPlan {
	return LaunchPlan{Kind: LaunchExternalScanner, Subject: strings.TrimSpace(subject)}
}

// BundledScannerLaunch starts a confined bundled scanner subprocess.
func BundledScannerLaunch(subject string, confinement *confine.Confinement) LaunchPlan {
	return LaunchPlan{Kind: LaunchBundledScanner, Subject: strings.TrimSpace(subject), Confinement: confinement}
}

// DocumentCoreLaunch starts the confined text CRDT process.
func DocumentCoreLaunch(confinement *confine.Confinement) LaunchPlan {
	return LaunchPlan{Kind: LaunchDocumentCore, Subject: "document_core", Confinement: confinement}
}

// OCREngineLaunch starts the confined bundled text recognizer for one image.
func OCREngineLaunch(confinement *confine.Confinement) LaunchPlan {
	return LaunchPlan{Kind: LaunchOCREngine, Subject: "ocr_engine", Confinement: confinement}
}

// ScratchDirEnv names the session scratch folder in an agent process's environment.
const ScratchDirEnv = "SCRATCH_DIR"

// ScratchEnv names a session's scratch folder and gives programs its private
// temporary folder.
func ScratchEnv(sessionScratch string) []string {
	temp := enginepaths.ProgramTempUnder(sessionScratch)
	return []string{ScratchDirEnv + "=" + sessionScratch, "TMPDIR=" + temp, "TMP=" + temp, "TEMP=" + temp}
}

// configuredCache keeps the person's own cache variable when it names a path
// under a default write root, so a command reuses that cache without gaining a
// write the floor lacks.
func configuredCache(name string) (string, bool) {
	value := os.Getenv(name)
	if !filepath.IsAbs(value) || !confine.DefaultWriteRootHolds(value) {
		return "", false
	}
	return value, true
}

// AgentLaunch starts a confined agent process. An agent command may start any
// toolchain, so it carries the toolchain catalog's environment.
func AgentLaunch(kind LaunchKind, subject string, confinement *confine.Confinement) LaunchPlan {
	plan := LaunchPlan{Kind: kind, Subject: strings.TrimSpace(subject), Confinement: confinement}
	if kind == LaunchAgentCommand {
		plan.Environment = EnvironmentReduced
		plan.ExtraEnv = toolchain.Environment(confine.CacheConventionDir(), configuredCache)
	}
	if confinement != nil && strings.TrimSpace(confinement.Workspaces.SessionScratch) != "" {
		scratch := confinement.Workspaces.SessionScratch
		plan.ExtraEnv = append(plan.ExtraEnv, ScratchEnv(scratch)...)
		if kind == LaunchAgentCommand && !confinement.HostExecution && filepath.IsAbs(scratch) {
			// The JVM ignores TMPDIR. Quote the property as one VM argument,
			// switching quote styles around embedded single quotes.
			temp := enginepaths.ProgramTempUnder(scratch)
			quoted := strings.ReplaceAll(temp, "'", `'"'"'`)
			// HotSpot's shared performance counters bypass java.io.tmpdir.
			plan.ExtraEnv = append(plan.ExtraEnv, "JAVA_TOOL_OPTIONS=-XX:+PerfDisableSharedMem -Djava.io.tmpdir='"+quoted+"'")
		}
	}
	return plan
}

// withoutConfinedGitFsmonitor disables Git's fsmonitor daemon inside a
// confined process unless the caller already supplied a Git config override.
func withoutConfinedGitFsmonitor(env []string, confinement confine.Confinement) []string {
	if confinement.HostExecution {
		return env
	}
	for _, entry := range env {
		key, _, ok := strings.Cut(entry, "=")
		if !ok {
			continue
		}
		if strings.EqualFold(key, "GIT_CONFIG_COUNT") || strings.EqualFold(key, "GIT_CONFIG_PARAMETERS") {
			return env
		}
	}
	return append(env,
		"GIT_CONFIG_COUNT=1",
		"GIT_CONFIG_KEY_0=core.fsmonitor",
		"GIT_CONFIG_VALUE_0=false",
	)
}

func (p LaunchPlan) validate() error {
	if p.Kind == "" {
		return fmt.Errorf("process launch plan is required")
	}
	if strings.TrimSpace(p.Subject) == "" {
		return fmt.Errorf("process launch subject is required")
	}
	if p.Environment != EnvironmentInherited && p.Environment != EnvironmentReduced {
		return fmt.Errorf("unknown process environment mode %q", p.Environment)
	}
	if p.Confinement != nil && p.Confinement.HostExecution && p.Kind != LaunchAgentCommand {
		return fmt.Errorf("host execution requires an agent command launch")
	}
	switch p.Kind {
	case LaunchHostInternal:
		if p.Confinement != nil {
			return fmt.Errorf("host-internal launch cannot carry agent confinement")
		}
		return nil
	case LaunchExternalScanner:
		if p.Confinement != nil {
			return fmt.Errorf("external scanner launch cannot carry confinement")
		}
		return nil
	case LaunchAgentCommand, LaunchBundledScanner, LaunchManagedBrowser, LaunchLocalMCP, LaunchDocumentCore, LaunchOCREngine:
		if err := confine.RequireApplied(p.Confinement != nil); err != nil {
			return err
		}
		if p.Confinement != nil && p.Confinement.Network == confine.NetworkProxyOnly && !confine.EgressBound(p.Confinement) {
			return fmt.Errorf("proxy confinement requires a live action lease")
		}
		return nil
	default:
		return fmt.Errorf("unknown process launch kind %q", p.Kind)
	}
}

// AgentLaunchOptions are the directory and environment inputs of one confined
// agent launch. Launches and launch lookups (which, type, command -v) build
// their options here, so discovery selects exactly what a launch would run.
// A program's exported NAME=value entries apply over the reduced environment
// and the boundary's own entries; a key the host reserves refuses with
// ErrBlockedEnvKey rather than being dropped.
func AgentLaunchOptions(launch LaunchPlan, dir string, environment, pathExtra []string) (ExecOpts, error) {
	launch = launch.WithReducedEnvironment()
	opts := ExecOpts{Launch: launch, Dir: dir, PathExtra: append([]string(nil), pathExtra...), AppendEnv: []string{"GIT_PAGER=cat"}}
	if len(environment) > 0 {
		defaultPath := defaultAgentPath(pathExtra)
		trusted := make(map[string]string, len(launch.TrustedEnvironment))
		for _, entry := range launch.TrustedEnvironment {
			name, value, ok := strings.Cut(entry, "=")
			if ok {
				trusted[name] = value
			}
		}
		opts.InlineEnv = make(map[string]string, len(environment))
		for _, entry := range environment {
			name, value, _ := strings.Cut(entry, "=")
			trimmed := strings.TrimSpace(name)
			// The program's own host-built value is not an export, even where this
			// child's boundary adds PATH directories the program's base lacks.
			if original, ok := trusted[name]; ok && original == value &&
				(reservedEnvKey(strings.ToUpper(trimmed)) || strings.EqualFold(trimmed, "GIT_PAGER")) {
				continue
			}
			if defaultPath != "" && strings.EqualFold(trimmed, "PATH") && value == defaultPath {
				continue
			}
			if strings.EqualFold(trimmed, "GIT_PAGER") && value == "cat" {
				continue
			}
			opts.InlineEnv[name] = value
		}
		if err := ValidateInlineEnv(opts.InlineEnv); err != nil {
			return ExecOpts{Launch: launch}, err
		}
	}
	return opts, nil
}

func defaultAgentPath(pathExtra []string) string {
	env, err := buildProcessEnv(ReducedEnviron(), nil, pathExtra)
	if err != nil {
		return ""
	}
	for _, entry := range env {
		if k, v, ok := strings.Cut(entry, "="); ok && k == "PATH" {
			return v
		}
	}
	return ""
}
