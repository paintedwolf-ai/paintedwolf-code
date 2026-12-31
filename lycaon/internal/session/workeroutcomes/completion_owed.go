package workeroutcomes

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/coordinator/guard"
	sessiontree "github.com/lycaon/lycaon/internal/session/tree"
	"github.com/lycaon/lycaon/pkg/api"
)

// ResultFacts holds live completion facts for a worker job.
type ResultFacts struct {
	Presented       bool
	Disposition     string
	Acknowledged    bool
	DecisionPending bool
}

// Decisions and pending changes can still require action after presentation.
func (f ResultFacts) Owed() bool {
	if f.DecisionPending {
		return true
	}
	if f.OverlayPending() {
		return true
	}
	return !f.Acknowledged && !f.Presented
}

// OverlayPending reports whether the result's changes still await promote,
// reject or shelve.
func (f ResultFacts) OverlayPending() bool {
	return f.Disposition == string(OverlayPending)
}

// CompletionObservation is a single coherent live snapshot of a worker job's
// obligation and renderable result notice at kick staging time.
type CompletionObservation struct {
	Owed      bool
	Facts     ResultFacts
	Notice    map[string]any
	HasNotice bool
	Attempt   int
	Decision  api.WorkerDecisionRequest
}

// ProgressClosureReader inspects the session's progress closure latch.
type ProgressClosureReader interface {
	Baseline(rootID string) (guard.ProgressClosureBaseline, bool)
}

// ResultFactsLookup reads live disposition and acknowledgement state for a job
// without constructing full result notices or path lists.
type ResultFactsLookup func(ctx context.Context, jobID string) (disposition string, acknowledged bool, ok bool, err error)

// CompletionOwed reads live state for jobID in sessionID and reports whether
// the completion still owes the coordinator a wake or kick. Any live-state
// read error is returned alongside owed=true so callers preserve the obligation
// for retry rather than treating an unavailable decision or result as settled.
func (m *Results) CompletionOwed(ctx context.Context, sessionID, jobID string) (bool, ResultFacts, error) {
	facts := ResultFacts{Disposition: "none"}
	jobID = strings.TrimSpace(jobID)
	if m == nil || jobID == "" {
		return true, facts, nil
	}
	var job *api.WorkerTask
	if m.tasks != nil {
		task, ok, err := m.tasks.ReadTask(ctx, jobID)
		if err != nil {
			return true, facts, err
		}
		if ok && task != nil {
			if !TaskResultStanding(task).StartsCoordinatorTurn() {
				return false, facts, nil
			}
			job = task
		}
	}
	switch {
	case m.resultFacts != nil:
		disp, ack, ok, err := m.resultFacts(ctx, jobID)
		if err != nil {
			return true, ResultFacts{}, fmt.Errorf("read worker result facts for %s: %w", jobID, err)
		}
		if ok {
			facts.Disposition = normalizeResultDisposition(disp)
			facts.Acknowledged = ack
		}
	case m.resultNotices != nil:
		notice, _, err := m.resultNotices(ctx, jobID)
		if err != nil {
			return true, ResultFacts{}, fmt.Errorf("read worker result notice for %s: %w", jobID, err)
		}
		if notice != nil {
			if disp, ok := notice["disposition"].(string); ok && strings.TrimSpace(disp) != "" {
				facts.Disposition = normalizeResultDisposition(disp)
			}
			if ack, ok := notice["acknowledged"].(bool); ok {
				facts.Acknowledged = ack
			}
		}
	case job != nil:
		facts.Disposition = dispositionFromTask(job)
	}
	closure, err := m.closureArmedForJob(ctx, sessionID, jobID)
	if err != nil {
		return true, ResultFacts{}, err
	}
	if closure {
		facts.Acknowledged = false
	}
	if m.decisions != nil {
		_, pending, err := m.decisions.GetByJob(ctx, jobID)
		if err != nil {
			return true, ResultFacts{}, fmt.Errorf("read worker decision for %s: %w", jobID, err)
		}
		facts.DecisionPending = pending
	}
	if m.presentation != nil {
		_, presented, err := m.presentation(ctx, sessionID, jobID)
		if err != nil {
			return true, ResultFacts{}, err
		}
		facts.Presented = presented
	}
	return closure || facts.Owed(), facts, nil
}

// ObserveCompletion takes a single coherent live snapshot of jobID for kick
// staging so clearance and rendering agree on the exact same state. Any read
// failure returns an error so staging preserves the kick for retry without
// rendering invented facts.
func (m *Results) ObserveCompletion(ctx context.Context, sessionID, jobID string) (CompletionObservation, error) {
	facts := ResultFacts{Disposition: "none"}
	jobID = strings.TrimSpace(jobID)
	if m == nil || jobID == "" {
		return CompletionObservation{Owed: true, Facts: facts}, nil
	}
	if m.tasks == nil {
		return m.observeCompletionOnce(ctx, sessionID, jobID)
	}
	for range maxConsistentReadAttempts {
		before, err := m.tasks.ParentGeneration(ctx, sessionID)
		if err != nil {
			return CompletionObservation{}, err
		}
		obs, err := m.observeCompletionOnce(ctx, sessionID, jobID)
		if err != nil {
			return CompletionObservation{}, err
		}
		after, err := m.tasks.ParentGeneration(ctx, sessionID)
		if err != nil {
			return CompletionObservation{}, err
		}
		if before == after {
			return obs, nil
		}
	}
	return CompletionObservation{}, ErrTornWorkerRead
}

func (m *Results) observeCompletionOnce(ctx context.Context, sessionID, jobID string) (CompletionObservation, error) {
	facts := ResultFacts{Disposition: "none"}
	var attempt int
	var decision api.WorkerDecisionRequest
	if m.tasks != nil {
		if task, ok := m.tasks.Get(jobID); ok && task != nil && !TaskResultStanding(task).StartsCoordinatorTurn() {
			return CompletionObservation{Owed: false, Facts: facts}, nil
		}
	}
	var notice map[string]any
	var hasNotice bool
	switch {
	case m.resultNotices != nil:
		raw, ordinal, err := m.resultNotices(ctx, jobID)
		if err != nil {
			return CompletionObservation{}, fmt.Errorf("read worker result notice for %s: %w", jobID, err)
		}
		if raw != nil {
			attempt = ordinal
			hasNotice = true
			notice = maps.Clone(raw)
			if disp, ok := notice["disposition"].(string); ok && strings.TrimSpace(disp) != "" {
				facts.Disposition = normalizeResultDisposition(disp)
				notice["disposition"] = facts.Disposition
			}
			if ack, ok := notice["acknowledged"].(bool); ok {
				facts.Acknowledged = ack
			}
		}
	case m.resultFacts != nil:
		disp, ack, ok, err := m.resultFacts(ctx, jobID)
		if err != nil {
			return CompletionObservation{}, fmt.Errorf("read worker result facts for %s: %w", jobID, err)
		}
		if ok {
			facts.Disposition = normalizeResultDisposition(disp)
			facts.Acknowledged = ack
		}
	case m.tasks != nil:
		task, ok, err := m.tasks.ReadTask(ctx, jobID)
		if err != nil {
			return CompletionObservation{}, fmt.Errorf("read worker job %s: %w", jobID, err)
		}
		if ok && task != nil {
			facts.Disposition = dispositionFromTask(task)
		}
	}
	closure, err := m.closureArmedForJob(ctx, sessionID, jobID)
	if err != nil {
		return CompletionObservation{}, err
	}
	if closure {
		facts.Acknowledged = false
		if notice != nil {
			notice["acknowledged"] = false
		}
	}
	if m.decisions != nil {
		req, pending, err := m.decisions.GetByJob(ctx, jobID)
		if err != nil {
			return CompletionObservation{}, fmt.Errorf("read worker decision for %s: %w", jobID, err)
		}
		facts.DecisionPending = pending
		if pending {
			decision = req
		}
	}
	if m.presentation != nil {
		ordinal, presented, err := m.presentation(ctx, sessionID, jobID)
		if err != nil {
			return CompletionObservation{}, err
		}
		if !facts.DecisionPending {
			if hasNotice && ordinal > 0 && attempt != ordinal {
				return CompletionObservation{}, ErrTornWorkerRead
			}
			attempt = ordinal
		}
		facts.Presented = presented
	}
	return CompletionObservation{
		Owed:      closure || facts.Owed(),
		Facts:     facts,
		Notice:    notice,
		HasNotice: hasNotice,
		Attempt:   attempt,
		Decision:  decision,
	}, nil
}

func (m *Results) closureArmedForJob(ctx context.Context, sessionID, jobID string) (bool, error) {
	if m == nil || m.closure == nil || jobID == "" || strings.TrimSpace(sessionID) == "" {
		return false, nil
	}
	rootID, err := sessiontree.RootOf(ctx, m.sessions, sessionID)
	if err != nil {
		return false, err
	}
	baseline, armed := m.closure.Baseline(rootID)
	return armed && slices.Contains(baseline.JobIDs, jobID), nil
}

func normalizeResultDisposition(disp string) string {
	switch strings.ToLower(strings.TrimSpace(disp)) {
	case "pending", "open":
		return "pending"
	case "landed", "merged":
		return "landed"
	case "undone":
		return "undone"
	case "rejected":
		return "rejected"
	case "shelved":
		return "shelved"
	default:
		return "none"
	}
}

func dispositionFromTask(task *api.WorkerTask) string {
	if task == nil {
		return "none"
	}
	if raw := strings.TrimSpace(string(task.ResultDisposition)); raw != "" {
		return normalizeResultDisposition(raw)
	}
	switch task.MergeStatus {
	case api.WorkerMergeStatusMerged:
		return "landed"
	case api.WorkerMergeStatusRejected:
		return "rejected"
	case api.WorkerMergeStatusPending:
		if task.EffectiveScope().IsWrite() && strings.TrimSpace(task.WorkspaceRoot) != "" {
			return "pending"
		}
	case api.WorkerMergeStatusApplying,
		api.WorkerMergeStatusRebasing,
		api.WorkerMergeStatusOrphaned,
		api.WorkerMergeStatusAborted:
		return "none"
	}
	return "none"
}
