package app

import (
	"context"
	"strings"

	"github.com/lycaon/lycaon/internal/coordinationrecords"
	"github.com/lycaon/lycaon/internal/cost"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

// wireRecordReaders connects coordination, catalog, cost, and secret record
// relations to their live host services on every tool invocation.
func (b *serveBuilder) wireRecordReaders() {
	if b.sessions == nil || b.sessions.Manager == nil || b.sessions.Manager.ToolContext == nil {
		return
	}
	var costTracker coordinationrecords.CostSource
	if b.storage.Database != nil {
		costTracker = cost.NewSQLTracker(b.storage.Database)
	}
	b.sessions.Manager.ToolContext.SetRecordReaders(func(ctx context.Context, tctx tools.ToolContext) *recordrelations.Readers {
		readers := &recordrelations.Readers{}
		visibleRoots := make(map[string]bool, len(tctx.Source.Roots))
		for _, r := range tctx.Source.Roots {
			if !r.Outside && strings.TrimSpace(r.ID) != "" {
				visibleRoots[r.ID] = true
			}
		}
		deps := coordinationrecords.Deps{
			SessionID:      tctx.Identity.SessionID,
			RootSessionID:  tctx.Identity.RootSessionID,
			ProjectID:      tctx.Identity.ProjectID,
			ChatSessionID:  tctx.ChatSessionID(),
			ActiveRootPath: tctx.ActiveRootPath(),
			IsWorker:       tctx.Identity.WorkerJobID != "" || tctx.Source.WorkerBranchRoot != "",
			WorkerJobID:    tctx.Identity.WorkerJobID,
			VisibleRoots:   visibleRoots,
			Costs:          costTracker,
		}
		if b.boards != nil && b.boards.Findings != nil {
			deps.Findings = b.boards.Findings
		}
		if b.security != nil && b.security.Capabilities != nil {
			deps.Secrets = b.security.Capabilities
		}
		if b.workflows != nil {
			resolver := b.workflows.Resolver
			deps.WorkflowResolver = &resolver
			if b.workflows.Drafts != nil {
				deps.WorkflowDrafts = b.workflows.Drafts
			}
			if b.workflows.Store != nil {
				deps.WorkflowRuns = appWorkflowRunSource{store: b.workflows.Store}
			}
		}
		coordinationrecords.Bind(readers, deps)
		return readers
	})
}

type appWorkflowRunSource struct {
	store interface{ ActiveBySession(context.Context, string) (*api.WorkflowRun, error) }
}

func (s appWorkflowRunSource) Runs(ctx context.Context, sessionID string) ([]api.WorkflowRun, error) {
	if s.store == nil || strings.TrimSpace(sessionID) == "" {
		return nil, nil
	}
	run, err := s.store.ActiveBySession(ctx, sessionID)
	if err != nil || run == nil {
		return nil, err
	}
	return []api.WorkflowRun{*run}, nil
}

func (s appWorkflowRunSource) Phases(_ context.Context, _ string) ([]coordinationrecords.WorkflowPhaseRecord, error) {
	return nil, nil
}
