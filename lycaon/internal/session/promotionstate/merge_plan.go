package promotionstate

import (
	"context"
	"log/slog"

	"github.com/lycaon/lycaon/internal/overlayplan"
	"github.com/lycaon/lycaon/pkg/api"
)

// Overlaps plans from what results change and build on, without how they merge.
func (m *Service) Overlaps(open Open) overlayplan.Plan {
	return overlayplan.Build(open.SessionID, open.Tasks, open.sources())
}

// Plan plans the landing of a chat's open results with how they merge now. It waits
// for a look at the files when something changed since the last one.
func (m *Service) Plan(ctx context.Context, open Open) (overlayplan.Plan, error) {
	plan := m.Overlaps(open)
	if m.looks.landing == nil || open.Lineage == nil || len(plan.Admitted()) == 0 {
		return plan, nil
	}
	judged, err := m.looks.judge(ctx, open, plan)
	if err != nil {
		return overlayplan.Plan{}, err
	}
	return m.with(open, judged), nil
}

// Published is Plan for a board that is published. It waits for nothing: until the
// files were looked at, results say that they are not judged yet.
func (m *Service) Published(open Open) overlayplan.Plan {
	plan := m.Overlaps(open)
	if m.looks.landing == nil || open.Lineage == nil || len(plan.Admitted()) == 0 {
		return plan
	}
	return m.with(open, m.looks.published(open, plan))
}

func (m *Service) with(open Open, judged map[string]overlayplan.Judged) overlayplan.Plan {
	src := open.sources()
	src.Merges, src.Judged = true, judged
	return overlayplan.Build(open.SessionID, open.Tasks, src)
}

// Judged is how one open result merges among the others now. ok is false for a
// result that the host would not land.
func (m *Service) Judged(ctx context.Context, sessionID, jobID string) (judged overlayplan.Judged, ok bool, err error) {
	if m.planSources.Tasks == nil {
		return judged, false, nil
	}
	tasks, err := m.planSources.Tasks(ctx, sessionID)
	if err != nil {
		return judged, false, err
	}
	open, err := m.Read(ctx, sessionID, tasks, m.planSources)
	if err != nil || m.looks.landing == nil || open.Lineage == nil {
		return judged, false, err
	}
	all, err := m.looks.judge(ctx, open, m.Overlaps(open))
	judged, ok = all[jobID]
	return judged, ok, err
}

// MergePlan is the landing plan as the coordinator reads it.
func (m *Service) MergePlan(ctx context.Context, sessionID string, tasks []api.WorkerTask) *api.OverlayMergePlan {
	return m.wire(ctx, sessionID, tasks, m.Plan)
}

// PublishedMergePlan is the landing plan for a board that is published.
func (m *Service) PublishedMergePlan(ctx context.Context, sessionID string, tasks []api.WorkerTask) *api.OverlayMergePlan {
	return m.wire(ctx, sessionID, tasks, func(_ context.Context, open Open) (overlayplan.Plan, error) { return m.Published(open), nil })
}

func (m *Service) wire(ctx context.Context, sessionID string, tasks []api.WorkerTask, planned func(context.Context, Open) (overlayplan.Plan, error)) *api.OverlayMergePlan {
	open, err := m.Read(ctx, sessionID, tasks, m.planSources)
	var plan overlayplan.Plan
	if err == nil {
		plan, err = planned(ctx, open)
	}
	if err != nil {
		slog.WarnContext(ctx, "plan how results land", "session_id", sessionID, "error", err)
		return nil
	}
	if open.Unread != nil {
		slog.WarnContext(ctx, "plan from reported paths", "session_id", sessionID, "error", open.Unread)
	}
	for _, e := range plan.Entries {
		if e.Unjudged != nil {
			slog.WarnContext(ctx, "judge how a result merges", "session_id", sessionID, "job_id", e.JobID, "error", e.Unjudged)
		}
	}
	wire := plan.Wire()
	if len(wire.Entries) == 0 {
		return nil
	}
	return &wire
}
