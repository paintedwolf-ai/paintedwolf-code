package workercontext

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/lycaon/lycaon/internal/coordinator/assembly"
	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/repoinfo"
	"github.com/lycaon/lycaon/internal/session/profiles"
	"github.com/lycaon/lycaon/internal/session/workerworkspace"
	"github.com/lycaon/lycaon/internal/toolpolicy"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/pkg/api"
)

type WorkflowRuns interface {
	Get(context.Context, string) (*api.WorkflowRun, error)
}

type WorkerRecords interface {
	Self(context.Context, workerrecords.Actor) (workerrecords.Worker, error)
}

// AgentsMDChainBuilder renders path-scoped AGENTS.md chain content for worker turns.
type AgentsMDChainBuilder func(ctx context.Context, sessionID, workspacePath string, paths []string) (api.Message, error)

// CompositeWorkerContext assembles worker prompt context from worker records,
// bound task jobs, and workflow run metadata.
type CompositeWorkerContext struct {
	Records       WorkerRecords
	PromptJob     func(context.Context, *api.Session) (*api.WorkerTask, error)
	Runs          WorkflowRuns
	Tools         LegToolLister
	Scans         WorkerScans
	AgentsMDChain AgentsMDChainBuilder
	Repo          repoinfo.Provider
	Topology      func(workflowID string) string
	AgentsFor     func(*api.Session) profiles.AgentProfileResolver
	MatcherFor    func(*api.Session) PlaybookMatcherInterface
	ReviewSubject func(ctx context.Context, jobID string) (worker, handle string, ok bool, err error)
}

func (c *CompositeWorkerContext) BuildWorkerPromptContext(ctx context.Context, childID string, sess *api.Session) (inject.WorkerLegContext, error) {
	if sess == nil || strings.TrimSpace(sess.ParentSessionID) == "" {
		return inject.WorkerLegContext{}, fmt.Errorf("not a worker child session")
	}
	if strings.TrimSpace(childID) != "" && childID != sess.ID {
		return inject.WorkerLegContext{}, fmt.Errorf("worker session %q does not match child %q", sess.ID, childID)
	}
	agentType := strings.TrimSpace(sess.AgentType)
	if agentType == "" {
		return inject.WorkerLegContext{}, fmt.Errorf("worker child session missing agent_type")
	}
	out := inject.WorkerLegContext{
		AgentType:       agentType,
		TopologyPattern: "pipeline",
		WorkspaceKind:   api.WorkerWorkspaceKindUnreadable,
	}
	var agents profiles.AgentProfileResolver
	var lister LegToolLister
	var matcher PlaybookMatcherInterface
	if c != nil {
		lister = c.Tools
		if c.AgentsFor != nil {
			agents = c.AgentsFor(sess)
		}
		if c.MatcherFor != nil {
			matcher = c.MatcherFor(sess)
		}
	}
	var task *api.WorkerTask
	var err error
	if c != nil && c.PromptJob != nil {
		task, err = c.PromptJob(ctx, sess)
		if err != nil {
			return inject.WorkerLegContext{}, err
		}
	}
	_, source := workerworkspace.PromptSource(sess, task)
	out.LegTools, err = resolveLegTools(toolpolicy.WithPythonSource(ctx, source), lister, agents, sess, agentType)
	if err != nil {
		return inject.WorkerLegContext{}, fmt.Errorf("%w: worker profile: %w", workerworkspace.ErrTaskUnread, err)
	}
	legFiles, runID, err := c.instructions(ctx, sess, task, &out)
	if err != nil {
		return inject.WorkerLegContext{}, fmt.Errorf("%w: %w", workerworkspace.ErrTaskUnread, err)
	}
	if c != nil {
		out.LayoutTopLevel = layoutTopLevelForWorker(ctx, c.Repo, sess.WorkspacePath)
	}
	if checklist, err := mergeWorkerChecklist(matcher, agentType, out.TopologyPattern, out.PhaseID); err != nil {
		return out, err
	} else if len(checklist) > 0 {
		out.Checklist = checklist
	}
	var scans WorkerScans
	if c != nil {
		scans = c.Scans
	}
	out, err = attachWorkerScanDigest(ctx, out, sess, runID, scans)
	if err != nil {
		return out, err
	}
	if c != nil && c.AgentsMDChain != nil {
		block, err := c.AgentsMDChain(ctx, sess.ID, sess.WorkspacePath, legFiles)
		if err != nil {
			return out, err
		}
		if strings.TrimSpace(block.Content) != "" {
			out.AgentsMDMessage = block
		}
	}
	return inject.BuildWorkerPromptContext(out), nil
}

func layoutTopLevelForWorker(ctx context.Context, repo repoinfo.Provider, workspacePath string) []string {
	workspacePath = strings.TrimSpace(workspacePath)
	if repo == nil || workspacePath == "" {
		return nil
	}
	brief, err := repo.Brief(ctx, workspacePath)
	if err != nil || brief == nil {
		return nil
	}
	if len(brief.Layout.TopLevel) > 0 {
		return append([]string(nil), brief.Layout.TopLevel...)
	}
	if len(brief.Layout.Files) == 0 {
		return nil
	}
	seen := map[string]struct{}{}
	out := make([]string, 0, 8)
	for _, f := range brief.Layout.Files {
		parts := strings.SplitN(filepath.ToSlash(f), "/", 2)
		name := parts[0]
		if len(parts) > 1 {
			name += "/"
		}
		if _, ok := seen[name]; ok {
			continue
		}
		seen[name] = struct{}{}
		out = append(out, name)
		if len(out) >= 12 {
			break
		}
	}
	return out
}

var _ PlaybookMatcherInterface = (*prompts.PlaybookMatcher)(nil)

var _ assembly.WorkerContextBuilder = (*CompositeWorkerContext)(nil)

// instructions reads each record once. A direct job may have no worker
// record. A round already tied to a worker must still belong to that worker.
func (c *CompositeWorkerContext) instructions(ctx context.Context, sess *api.Session, task *api.WorkerTask, out *inject.WorkerLegContext) ([]string, string, error) {
	if c == nil {
		return nil, "", nil
	}
	var w workerrecords.Worker
	if c.Records != nil {
		actor := workerrecords.Actor{SessionID: sess.ID, Role: workerrecords.RoleWorker, PrincipalID: sess.ID}
		worker, err := c.Records.Self(ctx, actor)
		if err != nil && !errors.Is(err, workerrecords.ErrWorkerNotFound) {
			return nil, "", fmt.Errorf("worker record: %w", err)
		}
		w = worker
	}
	out.LegID, out.PhaseID = w.WorkflowWorkID, w.WorkflowPhase
	out.CompletionCriteria = append([]string(nil), w.Criteria...)
	out.RequiresIsolation = w.ScopeMode == workerrecords.ScopeWrite
	files, runID := w.Files, w.WorkflowRunID
	if task != nil {
		if task.ChildSessionID != sess.ID || task.ParentSessionID != sess.ParentSessionID || task.WorkerRecordID != "" && task.WorkerRecordID != w.ID {
			return nil, "", fmt.Errorf("worker task %q does not match child session %q", task.ID, sess.ID)
		}
		if runID == "" {
			runID = task.WorkflowRunID
		}
		if out.PhaseID == "" {
			out.PhaseID = task.WorkflowPhase
		}
		// Admission applied the plan default. An empty job list is final.
		files = task.Files
		out.WorkspaceKind = workerrecords.WorkspaceKindOf(task)
		out.RequiresIsolation = out.RequiresIsolation || task.EffectiveScope().IsWrite() || task.IsolatedWorkspace
		if c.ReviewSubject != nil {
			worker, handle, reviewer, err := c.ReviewSubject(ctx, task.ID)
			if err != nil {
				return nil, "", fmt.Errorf("review subject: %w", err)
			}
			if task.ReviewOf != "" && (!reviewer || handle != task.ReviewOf || worker == "") {
				return nil, "", fmt.Errorf("missing review subject for job %q", task.ID)
			}
			if reviewer {
				out.ReviewHandle, out.ReviewWorker = handle, worker
			}
		}
	}
	if runID != "" && c.Runs != nil {
		run, err := c.Runs.Get(ctx, runID)
		if err != nil {
			return nil, "", fmt.Errorf("workflow run: %w", err)
		}
		if run == nil {
			return nil, "", fmt.Errorf("workflow run %q not found", runID)
		}
		out.WorkflowID = strings.TrimSpace(run.WorkflowID)
		if out.PhaseID == "" {
			out.PhaseID = strings.TrimSpace(run.CurrentPhase)
		}
		if c.Topology != nil && out.WorkflowID != "" {
			out.TopologyPattern = c.Topology(out.WorkflowID)
		}
	}
	return files, runID, nil
}
