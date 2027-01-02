// Package gitexec invokes the bundled toolchain through one hardened boundary.
package gitexec

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/exec"
	"github.com/lycaon/lycaon/internal/gitcredential"
	"github.com/lycaon/lycaon/internal/githelper"
	"github.com/lycaon/lycaon/internal/gitrepo"
	"github.com/lycaon/lycaon/internal/gitstate"
	"github.com/lycaon/lycaon/internal/policycode"
)

// Profile selects hermetic vs network-capable invocation.
type Profile int

const (
	// ProfileHermetic covers local operations.
	ProfileHermetic Profile = iota
	// ProfileNetwork adds remote credentials.
	ProfileNetwork
)

// Identity supplies author and committer metadata.
type Identity struct {
	Name      string
	Email     string
	Timestamp time.Time
}

// Opts configures one gitexec.Run invocation.
type Opts struct {
	Profile  Profile
	Identity *Identity // commit and tag metadata
	// RemoteURL overrides the repository-derived credential target.
	RemoteURL   string
	Timeout     time.Duration // defaults to exec.DefaultGitTimeout
	MaxOutput   int64         // defaults to exec.DefaultMaxOutputBytes
	ExtraConfig []string      // key=value overrides
	// HostSign explicitly authorizes a host-launched commit or tag to use the
	// user's trusted global signing configuration. Signing authority is never
	// inferred from raw argv tokens (such as a commit message "-S").
	HostSign bool
	// IndexFile selects a host-owned scratch index for preparing a reviewed change.
	IndexFile string
	// Input carries a host-built Git plumbing protocol, never shell text. It
	// streams to stdin, so its size follows the operation it describes.
	Input []byte
	// Started names the process that becomes Git once Started has returned. On
	// an error, or if this program ends before, it never does. Git has no input
	// then, so it does not go with Input.
	Started func(pid int) error
	// Offline refuses every Git transport, local paths included, whatever the
	// subcommand or repository configuration.
	Offline bool
	// ReflogAction names the command Git records its ref updates under; empty
	// keeps Git's own.
	ReflogAction string
	// EnglishMessages keeps Git's messages untranslated, for a caller that reads one.
	EnglishMessages bool
	// GitDir sets GIT_DIR directly instead of discovering .git from projectDir.
	GitDir string
	// CommonDir sets GIT_COMMON_DIR directly so Git does not read <git-dir>/commondir.
	CommonDir string
	// WorkTree sets GIT_WORK_TREE directly so Git does not obey core.worktree.
	WorkTree string
	// ObjectDir sets GIT_OBJECT_DIRECTORY directly so Git does not open <common-dir>/objects
	// or read its objects/info/alternates file.
	ObjectDir string
	// AlternateObjectDirs sets GIT_ALTERNATE_OBJECT_DIRECTORIES directly.
	AlternateObjectDirs []string
	// DisableGrafts sets GIT_GRAFT_FILE to the null device so Git does not read info/grafts.
	DisableGrafts bool
	// NoReplaceObjects sets GIT_NO_REPLACE_OBJECTS=1 so Git ignores refs/replace/*.
	NoReplaceObjects bool
}

// hostConfigReader reads user transport and signing configuration.
type hostConfigReader interface {
	// HelperFor returns the configured credential helper.
	HelperFor(ctx context.Context, remoteURL string) string
	// SSHCommand returns the configured SSH command.
	SSHCommand(ctx context.Context) string
	// SigningConfig returns user-owned global signing settings.
	SigningConfig(ctx context.Context) HostSigningConfig
}

// hostSSHCommand is the user's SSH command for host launches; an agent launch
// uses its confinement's SSH transport instead.
func (e execution) hostSSHCommand(ctx context.Context) string {
	if agentLaunched(ctx) {
		return ""
	}
	return e.resolveSSHCommand(ctx)
}

func (e execution) resolveSSHCommand(ctx context.Context) string {
	h := e.hostConfig
	if h == nil {
		return ""
	}
	return strings.TrimSpace(h.SSHCommand(ctx))
}

// hostSigningEntries returns user-owned global signing -c overrides when a
// host launch carries the explicit typed HostSign option. Signing authority is
// never inferred from raw argv tokens, and agent launches stay confined and
// never inherit host signing configuration.
func (e execution) hostSigningEntries(ctx context.Context, opts Opts) ([]string, error) {
	if !opts.HostSign || agentLaunched(ctx) {
		return nil, nil
	}
	var cfg HostSigningConfig
	if e.hostConfig != nil {
		cfg = e.hostConfig.SigningConfig(ctx)
	}
	if !hasTrustedSigningIdentity(cfg, opts.ExtraConfig) {
		return nil, &SigningUnsupportedError{
			Detail: "signed commits requested; no trusted user.signingkey configured in global git config",
		}
	}
	return hostSigningConfigEntries(cfg), nil
}

// SigningUnsupportedError reports unavailable commit or tag signing.
type SigningUnsupportedError struct {
	Detail string
}

func (e *SigningUnsupportedError) Error() string {
	if strings.TrimSpace(e.Detail) == "" {
		return "gitexec: signing unsupported"
	}
	return "gitexec: signing unsupported: " + e.Detail
}

// Code returns the structured reject code for tool/API mapping.
func (e *SigningUnsupportedError) Code() policycode.Code { return policycode.GitSigningUnsupported }

// Run invokes the bundled git with neutralization and hermetic env.
func Run(ctx context.Context, projectDir string, args []string, opts Opts) ([]byte, int, error) {
	return productionExecution().run(ctx, projectDir, args, opts, nil)
}

// RunTo streams stdout to a caller-owned sink and returns separate diagnostics.
func RunTo(ctx context.Context, projectDir string, args []string, opts Opts, stdout io.Writer) ([]byte, int, error) {
	if stdout == nil {
		return nil, -1, fmt.Errorf("git output sink is required")
	}
	return productionExecution().run(ctx, projectDir, args, opts, stdout)
}

// Change is Run for a command that changes a repository.
func Change(effect gitstate.Effect, projectDir string, args []string, opts Opts) ([]byte, int, error) {
	return Run(effect, projectDir, args, opts)
}

// ChangeTo is RunTo for a command that changes a repository.
func ChangeTo(effect gitstate.Effect, projectDir string, args []string, opts Opts, stdout io.Writer) ([]byte, int, error) {
	return RunTo(effect, projectDir, args, opts, stdout)
}

func (e execution) run(ctx context.Context, projectDir string, args []string, opts Opts, stdout io.Writer) ([]byte, int, error) {
	bin, err := e.binaryPath()
	if err != nil {
		return nil, -1, err
	}
	cwd, err := validateProjectDir(projectDir)
	if err != nil {
		return nil, -1, err
	}
	launch, err := launchPlan(ctx, "git")
	if err != nil {
		return nil, -1, err
	}
	if err := e.auditRepoConfig(ctx, cwd, opts); err != nil {
		return nil, -1, err
	}
	hostSigning, err := e.hostSigningEntries(ctx, opts)
	if err != nil {
		return nil, -1, err
	}
	argv, network, err := e.buildArgvWithSigning(ctx, cwd, opts, args, hostSigning)
	if err != nil {
		return nil, -1, err
	}
	env, err := e.buildEnv(ctx, bin, opts, len(hostSigning) > 0)
	if err != nil {
		return nil, -1, err
	}
	// An agent launch takes its proxy and SSH transport from its confinement.
	if opts.Profile == ProfileNetwork && launch.Kind != exec.LaunchAgentCommand {
		plan, err := planFor(e.proxyConfiguration(), network.remote)
		if err != nil {
			return nil, -1, err
		}
		env = append(env, plan.Environment()...)
	}
	var started func(pid int)
	if agent, ok := AgentLaunchFrom(ctx); ok && opts.Profile == ProfileNetwork && (agent.Credentials != nil || agent.SSH != nil || agent.WithheldAgent != nil) {
		if agent.Credentials != nil {
			env = append(env, gitcredential.SocketEnv+"="+agent.Credentials.Socket())
		}
		if agent.SSH != nil && agent.SSH.HasDialer() {
			launch = launch.WithManagedGitSSHSocket(agent.SSH.Socket())
			if launch.Confinement == nil {
				env = append(env, githelper.SSHSocketEnv+"="+agent.SSH.Socket())
			}
		}
		// One network Git per command: a second launch cannot rebind the
		// services, so its helper requests fail closed.
		started = func(pid int) {
			if agent.Credentials != nil {
				_ = agent.Credentials.service.Bind(pid)
			}
			if agent.SSH != nil {
				_ = agent.SSH.Bind(pid)
			}
			if agent.WithheldAgent != nil {
				_ = agent.WithheldAgent.Bind(pid)
			}
		}
	} else if network.helper == hostHelperVault {
		service, err := e.credentialService(ctx, bin)
		if err != nil {
			return nil, -1, fmt.Errorf("gitexec: start credential service: %w", err)
		}
		defer func() { _ = service.stop() }()
		env = append(env, gitcredential.SocketEnv+"="+service.socket)
		// An unbound service answers no helper, so a failed bind fails closed.
		started = func(pid int) { _ = service.bind(pid) }
	}

	timeout := opts.Timeout
	if timeout <= 0 {
		timeout = exec.DefaultGitTimeout
	}
	maxOut := int(opts.MaxOutput)
	if maxOut <= 0 {
		maxOut = exec.DefaultMaxOutputBytes
	}

	var stdin *exec.StdinSpec
	if len(opts.Input) > 0 {
		stdin = &exec.StdinSpec{Reader: io.NopCloser(bytes.NewReader(opts.Input))}
	}
	var refused error
	if opts.Started != nil {
		if stdin != nil {
			return nil, -1, errors.New("gitexec: a held start takes no input")
		}
		read, write, err := os.Pipe()
		if err != nil {
			return nil, -1, err
		}
		defer func() { _, _ = read.Close(), write.Close() }()
		stdin = &exec.StdinSpec{Reader: read}
		// Only a whole line starts Git; a pipe closed by our end does not.
		bin, argv = "/bin/sh", append([]string{"-c", `read -r go && exec "$@"`, "git", bin}, argv...)
		bind := started
		started = func(pid int) {
			if bind != nil {
				bind(pid)
			}
			if refused = opts.Started(pid); refused == nil {
				_, refused = write.WriteString("go\n")
			}
			_ = write.Close()
		}
	}
	out, diagnostics, code, err := exec.RunSeparate(ctx, bin, argv, exec.ExecOpts{
		Launch:         launch,
		Dir:            cwd,
		Timeout:        timeout,
		MaxOutputBytes: maxOut,
		Stdout:         stdout,
		AppendEnv:      env,
		Stdin:          stdin,
		Started:        started,
	})
	if stdout != nil {
		out = diagnostics
	} else if code != 0 {
		out = append(out, diagnostics...)
	}
	if refused != nil {
		return out, code, refused
	}
	if err == nil && code != 0 {
		// The exit status of a canceled Git is how it was stopped, not an answer.
		err = ctx.Err()
	}
	if err != nil {
		return out, code, err
	}
	if code != 0 {
		effectiveOpts := opts
		if len(hostSigning) > 0 {
			effectiveOpts.ExtraConfig = append(append([]string{}, hostSigning...), opts.ExtraConfig...)
		}
		if se := signingUnsupported(args, effectiveOpts); se != nil {
			return out, code, se
		}
	}
	return out, code, nil
}

// validateProjectDir shares canonical spelling with repository discovery.
func validateProjectDir(projectDir string) (string, error) {
	if strings.TrimSpace(projectDir) == "" {
		return "", fmt.Errorf("gitexec: project dir is required")
	}
	root := gitrepo.CanonicalDir(projectDir)
	if root == "" {
		return "", fmt.Errorf("gitexec: project dir cannot be made absolute: %q", projectDir)
	}
	info, err := os.Stat(root)
	if err != nil {
		return "", fmt.Errorf("gitexec: project dir: %w", err)
	}
	if !info.IsDir() {
		return "", fmt.Errorf("gitexec: project dir is not a directory")
	}
	return root, nil
}

// networkFacts are what a network invocation needs beyond its argv.
type networkFacts struct {
	// remote is the URL the invocation contacts, when it can be determined.
	remote string
	helper hostHelper
}

func (e execution) buildArgvWithSigning(ctx context.Context, cwd string, opts Opts, args []string, hostSigning []string) ([]string, networkFacts, error) {
	var network networkFacts
	prefix, err := e.neutralizeArgs(e.hostSSHCommand(ctx))
	if err != nil {
		return nil, network, err
	}
	// Override order is security-sensitive.
	out := append([]string{}, prefix...)
	out = append(out, transportArgs(ctx)...)
	out = append(out, e.lfsFilterArgs()...)
	if opts.DisableGrafts {
		out = append(out, "-c", "advice.graftFileDeprecated=false")
	}
	for _, kv := range hostSigning {
		kv = strings.TrimSpace(kv)
		if kv == "" {
			continue
		}
		out = append(out, "-c", kv)
	}
	for _, kv := range opts.ExtraConfig {
		kv = strings.TrimSpace(kv)
		if kv == "" {
			continue
		}
		out = append(out, "-c", kv)
	}
	if opts.Profile == ProfileNetwork {
		network.remote = strings.TrimSpace(opts.RemoteURL)
		if network.remote == "" {
			network.remote = e.remoteURLFor(ctx, cwd, args)
		}
		if agent, ok := AgentLaunchFrom(ctx); ok {
			if agent.Credentials != nil {
				helper, err := e.executablePath()
				if err != nil {
					return nil, networkFacts{}, fmt.Errorf("resolve built-in credential helper: %w", err)
				}
				out = append(out, "-c", "credential.helper=!"+shellQuote(helper)+" "+string(hostHelperVault))
			}
		} else if h := e.hostConfig; h != nil {
			resolved, selected, err := e.resolveCredentialHelper(h.HelperFor(ctx, network.remote))
			if err != nil {
				return nil, networkFacts{}, err
			}
			if resolved != "" {
				out = append(out, "-c", "credential.helper="+resolved)
				network.helper = selected
			}
		}
	}
	return append(out, diffDriverFlagArgs(args)...), network, nil
}
