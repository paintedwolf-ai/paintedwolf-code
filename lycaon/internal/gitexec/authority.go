package gitexec

import (
	"context"
	"errors"
	"os"
	"strings"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/exec"
	"github.com/lycaon/lycaon/internal/sshproxy"
)

// ErrLaunchAuthorityRequired refuses a Git launch inside an agent's tool call
// that names neither the agent's admitted launch nor a host purpose.
var ErrLaunchAuthorityRequired = errors.New("gitexec: agent context requires an admitted launch or a named host purpose")

type authorityKey struct{}

type authority struct {
	agentEntry bool
	hostReason string
	agent      *AgentLaunch
}

// AgentLaunch is one agent Git command's admitted launch.
type AgentLaunch struct {
	Plan      exec.LaunchPlan
	Workspace confine.ActionWorkspace
	// Credentials serves a network command's Git; nil leaves it without any.
	Credentials *AgentCredentials
	// SSH serves mediated SSH connections for a network command's Git; nil leaves SSH on its default path.
	SSH           *AgentSSH
	WithheldAgent *sshproxy.WithheldAgent
}

// AgentEntry marks ctx as an agent's tool call. Git launched under it runs
// only with WithAgentLaunch or WithHostPurpose; omission refuses rather than
// inheriting host authority.
func AgentEntry(ctx context.Context) context.Context {
	return context.WithValue(ctx, authorityKey{}, authority{agentEntry: true})
}

// WithAgentLaunch runs every Git process under ctx with the agent's admitted
// confined launch.
func WithAgentLaunch(ctx context.Context, launch AgentLaunch) context.Context {
	return context.WithValue(ctx, authorityKey{}, authority{agentEntry: true, agent: &launch})
}

// WithHostPurpose runs Git under ctx as host bookkeeping the agent did not
// choose. Inside an agent tool call each purpose is a reviewed exception. It
// never replaces an admitted agent launch: Git started for an agent's command
// stays under that launch.
func WithHostPurpose(ctx context.Context, purpose string) context.Context {
	current, _ := ctx.Value(authorityKey{}).(authority)
	if current.agent != nil {
		return ctx
	}
	return context.WithValue(ctx, authorityKey{}, authority{agentEntry: current.agentEntry, hostReason: strings.TrimSpace(purpose)})
}

// AgentLaunchFrom reports the admitted agent launch on ctx.
func AgentLaunchFrom(ctx context.Context) (AgentLaunch, bool) {
	a, _ := ctx.Value(authorityKey{}).(authority)
	if a.agent == nil {
		return AgentLaunch{}, false
	}
	return *a.agent, true
}

// MakeScratch creates a private staging directory for Git and its host-side
// preparation, closed to every other command, and the call that removes it. What
// a crash leaves is removed as well.
func MakeScratch(ctx context.Context, pattern string) (string, func(), error) {
	plan, err := launchPlan(ctx, "git")
	if err != nil {
		return "", nil, err
	}
	launch, _ := AgentLaunchFrom(ctx)
	if root := launch.Workspace.Path(); root != "" {
		// Whoever made the workspace has it removed after a crash.
		dir, err := os.MkdirTemp(root, pattern)
		return dir, func() { _ = os.RemoveAll(dir) }, err
	}
	if plan.Kind == exec.LaunchAgentCommand {
		return "", nil, errors.New("git operation workspace unavailable")
	}
	workspace, err := confine.NewActionWorkspace()
	if err != nil {
		return "", nil, err
	}
	remove := exec.TrackScratchDir(workspace.Path())
	dir, err := os.MkdirTemp(workspace.Path(), pattern)
	if err != nil {
		remove()
		return "", nil, err
	}
	return dir, remove, nil
}

// InCopy runs every Git process under ctx for folder, a copy of a repository that
// MakeScratch made room for. The person's path rules hold for the files in their
// own place; the caller judges each change there before it makes it.
func InCopy(ctx context.Context, folder string) (context.Context, error) {
	return within(ctx, func(lease *confine.ActionLease) (*confine.Confinement, func() error, error) {
		return lease.InCopy(folder)
	})
}

// Approved runs every Git process under ctx with the places open that a person's
// answer allowed it to read and to change.
func Approved(ctx context.Context, reads, writes []string) (context.Context, error) {
	return within(ctx, func(lease *confine.ActionLease) (*confine.Confinement, func() error, error) {
		return lease.Approved(reads, writes)
	})
}

// FindingChanges runs every Git process under ctx so that it can tell that a file
// under a path rule changed. A file whose attributes are closed counts as
// unchanged for Git, and then nobody is asked about it.
func FindingChanges(ctx context.Context) (context.Context, error) {
	return within(ctx, (*confine.ActionLease).ShowingAttributes)
}

// within replaces the boundary of the launch on ctx with one derived from it.
func within(ctx context.Context, derive func(*confine.ActionLease) (*confine.Confinement, func() error, error)) (context.Context, error) {
	launch, ok := AgentLaunchFrom(ctx)
	if !ok || launch.Plan.Confinement == nil || launch.Plan.ActionLease == nil {
		return ctx, nil
	}
	boundary, unchanged, err := derive(launch.Plan.ActionLease)
	if err != nil {
		return nil, err
	}
	admitted := launch.Plan.CurrentAuthority
	launch.Plan.Confinement = boundary
	launch.Plan.CurrentAuthority = func(ctx context.Context) error {
		if admitted != nil {
			if err := admitted(ctx); err != nil {
				return err
			}
		}
		return unchanged()
	}
	return WithAgentLaunch(ctx, launch), nil
}

// launchPlan selects the process authority for one Git subprocess.
func launchPlan(ctx context.Context, subject string) (exec.LaunchPlan, error) {
	a, _ := ctx.Value(authorityKey{}).(authority)
	switch {
	case a.agent != nil:
		plan := a.agent.Plan
		plan.Subject = subject
		return plan, nil
	case a.hostReason != "":
		return exec.HostLaunch(subject + ":" + a.hostReason), nil
	case a.agentEntry:
		return exec.LaunchPlan{}, ErrLaunchAuthorityRequired
	default:
		return exec.HostLaunch(subject), nil
	}
}

func agentLaunched(ctx context.Context) bool {
	_, ok := AgentLaunchFrom(ctx)
	return ok
}

// hostPurposeInAgentEntry reports host bookkeeping inside an agent's tool
// call; every such purpose is local.
func hostPurposeInAgentEntry(ctx context.Context) bool {
	a, _ := ctx.Value(authorityKey{}).(authority)
	return a.agent == nil && a.agentEntry && a.hostReason != ""
}
