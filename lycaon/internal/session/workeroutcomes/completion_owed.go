package workeroutcomes

import (
	"context"
	"maps"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/coordinator/guard"
	sessiontree "github.com/lycaon/lycaon/internal/session/tree"
	"github.com/lycaon/lycaon/pkg/api"
)

// ResultFacts holds live completion facts for a worker job.
type ResultFacts struct {
	Disposition     string
	Acknowledged    bool
	DecisionPending bool
}

// Owed reports whether a completion with these facts still owes the
// coordinator a wake or kick. A completion is owed unless it is acknowledged,
// its disposition is not pending, and no worker decision is pending.
func (f ResultFacts) Owed() bool {
	if f.DecisionPending {
		return true
	}
	if f.Disposition == "pending" {
		return true
	}
	return !f.Acknowledged
}

// ProgressClosureReader inspects the session's progress closure latch.
type ProgressClosureReader interface {
	Baseline(rootID string) (guard.ProgressClosureBaseline, bool)
}

// CompletionOwed reads live state for jobID in sessionID and reports whether
// the completion still owes the coordinator a wake or kick.
func (m *Results) CompletionOwed(ctx context.Context, sessionID, jobID string) (bool, ResultFacts) {
	facts := ResultFacts{Disposition: "none"}
	jobID = strings.TrimSpace(jobID)
	if m == nil || jobID == "" {
		return true, facts
	}
	var noticeLoaded bool
	if m.resultNotices != nil {
		if notice, ok, err := m.resultNotices(ctx, jobID); err == nil && ok && notice != nil {
			noticeLoaded = true
			if disp, ok := notice["disposition"].(string); ok && strings.TrimSpace(disp) != "" {
				facts.Disposition = normalizeResultDisposition(disp)
			}
			if ack, ok := notice["acknowledged"].(bool); ok {
				facts.Acknowledged = ack
			}
		}
	}
	if !noticeLoaded && m.tasks != nil {
		if task, ok := m.tasks.Get(jobID); ok && task != nil {
			facts.Disposition = dispositionFromTask(task)
		}
	}
	if m.closureArmedForJob(ctx, sessionID, jobID) {
		facts.Acknowledged = false
	}
	if m.decisions != nil {
		if _, pending, err := m.decisions.GetByJob(ctx, jobID); err == nil && pending {
			facts.DecisionPending = true
		}
	}
	return facts.Owed(), facts
}

// CompletedResult loads the live result notice for jobID at kick render time,
// reconciling acknowledgement against the session's progress closure latch.
func (m *Results) CompletedResult(ctx context.Context, sessionID, jobID string) (map[string]any, bool, error) {
	jobID = strings.TrimSpace(jobID)
	if m == nil || m.resultNotices == nil || jobID == "" {
		return nil, false, nil
	}
	notice, ok, err := m.resultNotices(ctx, jobID)
	if err != nil || !ok || notice == nil {
		return nil, ok, err
	}
	out := maps.Clone(notice)
	if disp, ok := out["disposition"].(string); ok && strings.TrimSpace(disp) != "" {
		out["disposition"] = normalizeResultDisposition(disp)
	}
	if m.closureArmedForJob(ctx, sessionID, jobID) {
		out["acknowledged"] = false
	}
	return out, true, nil
}

func (m *Results) closureArmedForJob(ctx context.Context, sessionID, jobID string) bool {
	if m == nil || m.closure == nil || jobID == "" {
		return false
	}
	rootID := strings.TrimSpace(sessionID)
	if rootID == "" {
		return false
	}
	if m.sessions != nil {
		rootID = sessiontree.RootID(ctx, m.sessions, rootID)
	}
	baseline, armed := m.closure.Baseline(rootID)
	return armed && slices.Contains(baseline.JobIDs, jobID)
}

func normalizeResultDisposition(disp string) string {
	switch strings.ToLower(strings.TrimSpace(disp)) {
	case "pending", "open":
		return "pending"
	case "landed", "merged":
		return "landed"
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
	}
	return "none"
}
