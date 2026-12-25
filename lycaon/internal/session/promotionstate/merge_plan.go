package promotionstate

import (
	"context"
	"log/slog"

	"github.com/lycaon/lycaon/internal/overlayplan"
	"github.com/lycaon/lycaon/pkg/api"
)

// Overlaps plans from what results change and build on, without how they merge.
func (o Open) Overlaps() overlayplan.Plan {
	return overlayplan.Build(o.SessionID, o.Tasks, o.sources())
}

// Plan plans the landing of a chat's open results with how they merge now. It waits
// for a look at the files when something changed since the last one.
func (m *Service) Plan(ctx context.Context, open Open) (overlayplan.Plan, error) {
	plan := open.Overlaps()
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
	plan := open.Overlaps()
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
	all, err := m.looks.judge(ctx, open, open.Overlaps())
	judged, ok = all[jobID]
	return judged, ok, err
}

// MergePlan is the landing plan as the coordinator reads it.
func (m *Service) MergePlan(ctx context.Context, sessionID string, tasks []api.WorkerTask) *api.OverlayMergePlan {
	return m.wire(ctx, sessionID, tasks, m.Plan)
}

// PublishedMergePlan is the landing plan for a board that is published.
func (m *Service) PublishedMergePlan(ctx context.Context, sessionID string, tasks []api.WorkerTask) *api.OverlayMergePlan {
	return m.wire(ctx, sessionID, tasks, func(ctx context.Context, open Open) (overlayplan.Plan, error) {
		plan := m.Published(open)
		if m.observe != nil {
			m.observe(ctx, sessionID, plan)
		}
		return plan, nil
	})
}

// Announce tells the observer how a chat's open results land, as a published board does.
func (m *Service) Announce(ctx context.Context, sessionID string) error {
	if m.planSources.Tasks == nil {
		return nil
	}
	tasks, err := m.planSources.Tasks(ctx, sessionID)
	if err != nil {
		return err
	}
	m.PublishedMergePlan(ctx, sessionID, tasks)
	return nil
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
