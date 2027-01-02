package workflow

import (
	"context"
	"errors"
	"fmt"
	"slices"

	scanfindings "github.com/lycaon/lycaon/internal/scan/findings"
	workflowcatalog "github.com/lycaon/lycaon/internal/workflow/catalog"
	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
	workflowpresentation "github.com/lycaon/lycaon/internal/workflow/presentation"
	workflowreview "github.com/lycaon/lycaon/internal/workflow/review"
	"github.com/lycaon/lycaon/internal/workflow/runstate"
	workflowvalidation "github.com/lycaon/lycaon/internal/workflow/validation"
	"github.com/lycaon/lycaon/pkg/api"
)

// InventoryAccounting accounts for a run's scanner groups from its accepted
// evidence and its latest candidate submission.
type InventoryAccounting struct {
	Runs            runstate.RunsRepository
	Vars            *runstate.Variables
	Resolver        *workflowcatalog.Resolver
	TranscriptStore reviewTranscript
	Coverage        *workflowreview.Coverage
	Verdicts        *workflowreview.Verdicts
}

// CandidateState says what the run holds of a verdict that was submitted and not
// accepted.
type CandidateState string

const (
	// CandidateAbsent: no verdict waits for a repair.
	CandidateAbsent CandidateState = "absent"
	// CandidateDraft: the verdict is readable, and the rows mark its groups.
	CandidateDraft CandidateState = "draft"
	// CandidateInvalid: the verdict has a defect, so no row is marked for it.
	CandidateInvalid CandidateState = "invalid"
	// CandidateUnavailable: the chat no longer holds the verdict.
	CandidateUnavailable CandidateState = "unavailable"
)

// reviewTranscript holds the refused verdicts of runs that an earlier version left.
type reviewTranscript interface {
	GetMessages(context.Context, string) ([]api.Message, error)
}

// InventoryAccountRow is one group's accounting status in a workflow run.
type InventoryAccountRow struct {
	ID             string
	Status         string
	Selected       bool
	Locationless   bool
	Candidate      bool
	MixedLocations bool
}

func accountRows(groups []scanfindings.InventoryGroup, account, candidate scanfindings.InventoryAccount, selector scanfindings.SetAside) []InventoryAccountRow {
	rows := make([]InventoryAccountRow, 0, len(groups))
	for _, g := range groups {
		status := "unaccounted"
		if account.Linked[g.ID] {
			status = "accepted_claim"
		} else if _, ok := account.SetAsideBy[g.ID]; ok {
			status = "accepted_set_aside"
		}
		_, candidateAside := candidate.SetAsideBy[g.ID]
		rows = append(rows, InventoryAccountRow{
			ID:             g.ID,
			Status:         status,
			Selected:       selector.Covers(g),
			Locationless:   len(g.Paths) == 0,
			Candidate:      candidate.Linked[g.ID] || candidateAside,
			MixedLocations: selectorPartlyMatches(selector, g),
		})
	}
	return rows
}

// candidateInventory never contributes to accepted accounting. Only a decoded,
// structurally valid candidate can supply the separately labeled draft view.
func (m *InventoryAccounting) candidateInventory(ctx context.Context, run *api.WorkflowRun, manifest workflowdef.Manifest, inventory workflowreview.RunInventory) (scanfindings.InventoryAccount, CandidateState, error) {
	empty := scanfindings.AccountInventory(inventory.Groups, nil, nil)
	vars, err := m.Runs.GetScaffoldVars(ctx, run.ID)
	if err != nil {
		return empty, "", err
	}
	repair, err := runstate.CurrentReviewRepair(vars, run.CurrentPhase)
	if err != nil {
		return empty, "", err
	}
	if repair == nil || repair.Candidate == nil && (repair.CandidateMessageID == "" || m.TranscriptStore == nil) {
		return empty, CandidateAbsent, nil
	}
	phase, err := manifest.CurrentPhase(run)
	if err != nil {
		return empty, "", err
	}
	if phase.ReviewLoop == nil {
		return empty, CandidateAbsent, nil
	}
	candidate := repair.Candidate
	if candidate == nil {
		messages, err := m.TranscriptStore.GetMessages(ctx, run.SessionID)
		if err != nil {
			return empty, "", err
		}
		i := slices.IndexFunc(messages, func(msg api.Message) bool {
			return msg.ID == repair.CandidateMessageID && msg.ToolResult != nil
		})
		if i < 0 {
			return empty, CandidateUnavailable, nil
		}
		candidate = messages[i].ToolResult.ToolArgs
	}
	account, err := m.candidateAccount(ctx, run, *phase.ReviewLoop, candidate, inventory.Groups)
	if errors.Is(err, errCandidateInvalid) {
		// A malformed candidate is a labeled draft state, not a read failure.
		return empty, CandidateInvalid, nil
	}
	if err != nil {
		return empty, "", err
	}
	return account, CandidateDraft, nil
}

// errCandidateInvalid marks a defect in the model-authored candidate verdict.
var errCandidateInvalid = errors.New("candidate verdict invalid")

// candidateAccount accounts the inventory against a candidate's verdict
// arguments. Defects in those arguments wrap errCandidateInvalid; any other
// error is a host read failure.
func (m *InventoryAccounting) candidateAccount(ctx context.Context, run *api.WorkflowRun, def workflowdef.ReviewLoopDef, args map[string]any, groups []scanfindings.InventoryGroup) (scanfindings.InventoryAccount, error) {
	var none scanfindings.InventoryAccount
	verdict, _, _, err := workflowreview.ParseSubmission(def, args)
	if err != nil {
		return none, fmt.Errorf("%w: %w", errCandidateInvalid, err)
	}
	rules, err := m.Verdicts.VerdictRulesFor(ctx, run)
	if err != nil {
		return none, err
	}
	if err := workflowvalidation.ValidateReviewLoopVerdict(def, verdict, rules); err != nil {
		return none, fmt.Errorf("%w: %w", errCandidateInvalid, err)
	}
	sets, err := workflowvalidation.ParseVerdictSetAsides(def, verdict)
	if err != nil {
		return none, fmt.Errorf("%w: %w", errCandidateInvalid, err)
	}
	byField, err := workflowvalidation.ParseVerdictClaims(def, verdict)
	if err != nil {
		return none, fmt.Errorf("%w: %w", errCandidateInvalid, err)
	}
	var linked []string
	for _, claims := range byField {
		for _, claim := range claims {
			linked = append(linked, claim.ScanGroupIDs...)
		}
	}
	account := scanfindings.AccountInventory(groups, linked, workflowpresentation.SetAsideSelectors(sets))
	if len(account.Unknown) > 0 {
		return none, fmt.Errorf("%w: unknown scan groups %v", errCandidateInvalid, account.Unknown)
	}
	return account, nil
}

func selectorPartlyMatches(selector scanfindings.SetAside, group scanfindings.InventoryGroup) bool {
	if !selector.HasSelector() || selector.Covers(group) {
		return false
	}
	for _, path := range group.Paths {
		one := group
		one.Paths = []string{path}
		if selector.Selects(one) {
			return true
		}
	}
	return false
}
