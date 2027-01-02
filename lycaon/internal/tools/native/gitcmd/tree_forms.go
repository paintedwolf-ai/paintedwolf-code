package gitcmd

import (
	"context"
	"slices"
	"sync"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/exec"
	"github.com/lycaon/lycaon/internal/gitexec"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native"
)

func (p Prepared) bindLaunch(ctx context.Context, tc tools.ToolContext, services []confine.HostService) (exec.LaunchPlan, func(context.Context, tools.AgentLaunchOutcome), error) {
	if p.writes {
		// Git finds out which files changed by their size and dates. One that
		// hides them counts as unchanged, and then nobody is asked about it.
		tc.Files.PathRules = slices.Clone(tc.Files.PathRules)
		for i := range tc.Files.PathRules {
			tc.Files.PathRules[i].ShowsAttributes = true
		}
	}
	return p.owners.Launch(ctx, tc, "git", p.commandLine(), services)
}

// readsWorktree reports whether the form reaches disk-backed worktree
// operations: its selected operation mode's declaration, else its command's.
func (p Prepared) readsWorktree() bool {
	if reads := p.operationMode.ReadsWorktree; reads != nil {
		return *reads
	}
	return *p.command.spec.ReadsWorktree
}

// One Git invocation can read the worktree to plan an operation and again to apply it.
func (p *Prepared) bindWorktreeDrafts(tc tools.ToolContext) {
	if !p.readsWorktree() {
		return
	}
	var once sync.Once
	var err error
	p.saveWorktreeDrafts = func(ctx context.Context) error {
		once.Do(func() {
			err = saveWorktreeDrafts(ctx, tc)
		})
		return err
	}
}

func saveWorktreeDrafts(ctx context.Context, tc tools.ToolContext) error {
	launch, ok := gitexec.AgentLaunchFrom(ctx)
	if !ok {
		return gitexec.ErrLaunchAuthorityRequired
	}
	if check := launch.Plan.CurrentAuthority; check != nil {
		if err := check(ctx); err != nil {
			return err
		}
	}
	_, err := tools.SaveLaunchDrafts(ctx, tc)
	return err
}

func (p Prepared) prepareWorktree(ctx context.Context) error {
	if p.saveWorktreeDrafts == nil {
		return nil
	}
	return p.saveWorktreeDrafts(ctx)
}

func (p Prepared) mutations() native.GitMutations {
	return native.GitMutations{
		Git: p.owners.Git, Boundary: p.owners.Boundary, View: p.view,
		BeforeWorktree: p.saveWorktreeDrafts,
		SessionStaged:  func(sessionID, root string) []string { return sessionStaged(p.owners, sessionID, root) },
	}
}
