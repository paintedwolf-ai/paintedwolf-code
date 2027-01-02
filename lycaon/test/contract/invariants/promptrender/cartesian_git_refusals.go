package promptrender

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/git"
	"github.com/lycaon/lycaon/internal/gitexec"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/oarcopy"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolreach"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/test/contract/internal/oarproducers"
)

// gitReadRefusals are the reasons that also stop a command which only reads.
var gitReadRefusals = []git.RefusalReason{
	git.RefusedLinkedStorageMissing, git.RefusedStorageLinkNotFollowed, git.RefusedGitViewUnavailable, git.RefusedGitCommandFailed,
}

// gitFileRefusals are the reasons that also stop a move, a removal or a bisect,
// which a reader may run without the commands that change branches or the index.
var gitFileRefusals = []git.RefusalReason{git.RefusedRepositoryChanged, git.RefusedMarksOfAnotherBisect}

// gitRefusal is one reason with what the host knows of it.
type gitRefusal struct {
	refused git.OperationError
	// names are the facts that the text must show.
	names []string
	// userTerminal is true when the reason's fix describes a command for the
	// user's own terminal outside the app rather than an agent call.
	userTerminal bool
}

// gitRefusals crosses every reason of the vocabulary with the facts its words
// read, so a new reason is covered once it has words.
func gitRefusals(ctx context.Context) ([]gitRefusal, error) {
	hints, err := guidance.LoadHintConfigStock()
	if err != nil {
		return nil, err
	}
	table := hints.HintCodes[policycode.GitOperationPrecondition.String()].Reasons
	if table == nil {
		return nil, errors.New("the Git refusal has no table of reasons")
	}
	var out []gitRefusal
	for _, reason := range git.AllRefusalReasonValues() {
		if reason == git.RefusedFolderHoldsRepository {
			realRefusals, err := realFolderRepositoryRefusals(ctx)
			if err != nil {
				return nil, err
			}
			out = append(out, realRefusals...)
			continue
		}
		words := table.Words[string(reason)]
		one := oarcopy.ReasonTable{Fact: table.Fact, Words: map[string]oarcopy.ReasonWords{string(reason): words}}
		reads := one.References()
		base := gitRefusal{refused: git.OperationError{Reason: reason}, userTerminal: words.UserTerminal}
		if slices.Contains(reads, oar.KeyGitRef.Name) {
			base.refused.Ref = "feature/login"
			base.names = append(base.names, base.refused.Ref)
		}
		if slices.Contains(reads, oar.KeyGitReplacedFolderFiles.Name) {
			base.refused.Paths = []string{"build"}
			base.refused.Files = 240
			base.names = append(base.names, "build", "240")
		}
		states := []gitRefusal{base}
		if slices.Contains(reads, oar.KeyGitOperation.Name) {
			states = nil
			for _, operation := range []string{"merge", "rebase", "cherry-pick", "revert"} {
				state := base
				state.refused.Operation = operation
				state.names = append(slices.Clone(base.names), operation)
				states = append(states, state)
			}
		}
		out = append(out, states...)
		if slices.Contains(reads, oar.KeyPath.Name) {
			for _, state := range states {
				state.refused.Paths = []string{"src/one.go", "src/two.go"}
				state.names = append(slices.Clone(state.names), state.refused.Paths...)
				out = append(out, state)
			}
		}
	}
	return out, nil
}

// realFolderRepositoryRefusals produces RefusedFolderHoldsRepository refusals
// from real folders of each .git kind: a .git directory, a linked worktree
// .git file, and a plain .git file.
func realFolderRepositoryRefusals(ctx context.Context) ([]gitRefusal, error) {
	tmp, err := os.MkdirTemp("", "pw-git-folder-refusal-*")
	if err != nil {
		return nil, err
	}
	defer func() { _ = os.RemoveAll(tmp) }()
	runGit := func(dir string, args ...string) error {
		out, code, err := gitexec.Run(ctx, dir, args, gitexec.Opts{
			ExtraConfig: []string{"user.name=Test", "user.email=test@example.com"},
		})
		if err != nil {
			return err
		}
		if code != 0 {
			return fmt.Errorf("git %v: %s", args, strings.TrimSpace(string(out)))
		}
		return nil
	}
	// Seed a sibling repository so `git worktree add` produces a real linked worktree.
	origin := filepath.Join(tmp, "origin")
	if err := os.MkdirAll(origin, 0o700); err != nil {
		return nil, err
	}
	if err := runGit(origin, "init", "-q"); err != nil {
		return nil, err
	}
	if err := os.WriteFile(filepath.Join(origin, "seed.txt"), []byte("seed\n"), 0o644); err != nil {
		return nil, err
	}
	if err := runGit(origin, "add", "seed.txt"); err != nil {
		return nil, err
	}
	if err := runGit(origin, "commit", "-q", "-m", "seed"); err != nil {
		return nil, err
	}

	kinds := []struct {
		kind  git.NestedGitKind
		setup func(repoDir string) error
	}{
		{
			kind: git.NestedGitDirectory,
			setup: func(repoDir string) error {
				return runGit(repoDir, "init", "-q", "vendor/library")
			},
		},
		{
			kind: git.NestedGitLink,
			setup: func(repoDir string) error {
				return runGit(origin, "worktree", "add", "-q", "--detach", filepath.Join(repoDir, "vendor", "library"))
			},
		},
		{
			kind: git.NestedGitEntry,
			setup: func(repoDir string) error {
				inner := filepath.Join(repoDir, "vendor", "library")
				if err := os.MkdirAll(inner, 0o755); err != nil {
					return err
				}
				return os.WriteFile(filepath.Join(inner, ".git"), []byte("not a gitdir pointer\n"), 0o644)
			},
		},
	}

	mgr := git.NewManager()
	out := make([]gitRefusal, 0, len(kinds))
	for _, tc := range kinds {
		repoDir := filepath.Join(tmp, "repo-"+string(tc.kind))
		if err := os.MkdirAll(repoDir, 0o700); err != nil {
			return nil, err
		}
		if err := runGit(repoDir, "init", "-q"); err != nil {
			return nil, err
		}
		if err := os.WriteFile(filepath.Join(repoDir, "vendor"), []byte("file\n"), 0o644); err != nil {
			return nil, err
		}
		if err := runGit(repoDir, "add", "vendor"); err != nil {
			return nil, err
		}
		if err := runGit(repoDir, "commit", "-q", "-m", "vendor file"); err != nil {
			return nil, err
		}
		if err := os.Remove(filepath.Join(repoDir, "vendor")); err != nil {
			return nil, err
		}
		if err := tc.setup(repoDir); err != nil {
			return nil, err
		}
		_, err := mgr.Restore(ctx, repoDir, git.GitRestoreOpts{Paths: []string{"vendor"}})
		var opErr *git.OperationError
		if !errors.As(err, &opErr) || opErr.Reason != git.RefusedFolderHoldsRepository || opErr.NestedKind != tc.kind {
			return nil, fmt.Errorf("real folder (%s): got %v, want RefusedFolderHoldsRepository with kind %s", tc.kind, err, tc.kind)
		}
		out = append(out, gitRefusal{
			refused: *opErr,
			names:   []string{"vendor", "vendor/library"},
		})
	}
	return out, nil
}

// runGitRefusals delivers each refusal to every recipient whose commands can
// meet it. No two reasons read the same, and each names what it is about.
func runGitRefusals(ctx context.Context, s *Stock, h *oarproducers.Harness, cells []oarproducers.AuthCell, sum *CartesianSummary) error {
	refusals, err := gitRefusals(ctx)
	if err != nil {
		return err
	}
	faults := make([]error, len(cells))
	delivered := make([]bool, len(cells))
	err = runCellSweeps(ctx, cells, sum, func(ctx context.Context, i int, cell oarproducers.AuthCell, part *CartesianSummary) error {
		if cell.Reach.Status("command") != toolreach.Callable || !cell.Reach.Program("git") {
			return nil
		}
		// The steps name `git status`, so whoever can meet a refusal must have it.
		if !cell.Reach.ProgramInvocation(ctx, "git", "status") {
			faults[i] = fmt.Errorf("%s: may run Git without git status", cell.Label)
			return nil
		}
		mutates := cell.Auth.Reader.Held()[toolcontract.ReachCommandMutation]
		operates := cell.Reach.ProgramInvocation(ctx, "git", "stash", "push")
		bodies := map[string]string{}
		for n, refusal := range refusals {
			reason := refusal.refused.Reason
			reads, files := slices.Contains(gitReadRefusals, reason), slices.Contains(gitFileRefusals, reason)
			if !operates && !reads && (!mutates || !files) {
				continue
			}
			if reason == git.RefusedGitViewUnavailable && cell.Role != oar.SessionRoleWorker {
				continue
			}
			label := fmt.Sprintf("git-refusal/%s/%d/%s", reason, n, cell.Label)
			obs := h.ObserveRejectedTool(ctx, cell, "command", nil, &toolrejection.ToolReject{Code: refusal.refused.Code(), Data: refusal.refused.Data()})
			if obs.Kind != oarproducers.RefusalDeliveryPolicyRule || obs.Body == "" {
				faults[i] = errors.Join(faults[i], fmt.Errorf("%s: the refusal lost its text: %+v", label, obs))
				continue
			}
			for _, name := range refusal.names {
				if !strings.Contains(obs.Body, name) {
					faults[i] = errors.Join(faults[i], fmt.Errorf("%s: the refusal does not name %q: %s", label, name, obs.Body))
				}
			}
			distinctKey := string(reason)
			if refusal.refused.NestedKind != "" {
				distinctKey += ":" + string(refusal.refused.NestedKind)
			}
			if other, same := bodies[obs.Body]; same && other != distinctKey {
				faults[i] = errors.Join(faults[i], fmt.Errorf("%s: reads the same as %s: %s", label, other, obs.Body))
			}
			bodies[obs.Body] = distinctKey
			delivered[i] = delivered[i] || operates
			checkObs := obs
			if refusal.userTerminal {
				// The fix describes a command for the user's own terminal outside
				// the app, not a call for the agent; keep remedyMissing on Body.
				checkObs.HostActions = ""
			}
			part.Violations = append(part.Violations, EvaluateDeliveredRefusalForTest(s, label, checkObs, cell.Auth, cell.Mode, cell.Posture, nil)...)
		}
		return nil
	})
	if !slices.Contains(delivered, true) {
		faults = append(faults, errors.New("no cell can change branches and the index"))
	}
	return errors.Join(append(faults, err)...)
}
