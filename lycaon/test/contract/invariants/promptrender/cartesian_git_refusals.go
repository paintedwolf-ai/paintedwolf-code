package promptrender

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/git"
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
func gitRefusals() ([]gitRefusal, error) {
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
		words := table.Words[string(reason)]
		one := oarcopy.ReasonTable{Fact: table.Fact, Words: map[string]oarcopy.ReasonWords{string(reason): words}}
		reads := one.References()
		base := gitRefusal{refused: git.OperationError{Reason: reason}, userTerminal: words.UserTerminal}
		if slices.Contains(reads, oar.KeyGitRef.Name) {
			base.refused.Ref = "feature/login"
			base.names = append(base.names, base.refused.Ref)
		}
		if slices.Contains(reads, oar.KeyGitNestedRepository.Name) {
			base.refused.Paths = []string{"vendor", "vendor/library"}
			base.names = append(base.names, base.refused.Paths...)
		} else if slices.Contains(reads, oar.KeyGitReplacedFolderFiles.Name) {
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

// runGitRefusals delivers each refusal to every recipient whose commands can
// meet it. No two reasons read the same, and each names what it is about.
func runGitRefusals(ctx context.Context, s *Stock, h *oarproducers.Harness, cells []oarproducers.AuthCell, sum *CartesianSummary) error {
	refusals, err := gitRefusals()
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
		bodies := map[string]git.RefusalReason{}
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
			if other, same := bodies[obs.Body]; same && other != reason {
				faults[i] = errors.Join(faults[i], fmt.Errorf("%s: reads the same as %s: %s", label, other, obs.Body))
			}
			bodies[obs.Body] = reason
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
