package sessionadmin

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/go-chi/chi/v5"
	"github.com/lycaon/lycaon/internal/api/httpio"
	"github.com/lycaon/lycaon/internal/api/requestscope"
	"github.com/lycaon/lycaon/internal/people"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/session/transcript"
	"github.com/lycaon/lycaon/internal/sourcebranch"
	"github.com/lycaon/lycaon/internal/workeridentity"
	"github.com/lycaon/lycaon/internal/workerworkspace"
	"github.com/lycaon/lycaon/internal/workspace"
	wire "github.com/lycaon/lycaon/pkg/api"
)

func (s *Navigation) HandleResolveMessageNavigation(w http.ResponseWriter, r *http.Request) {
	var req wire.ResolveMessageNavigationRequest
	if err := httpio.DecodeJSON(w, r, &req); err != nil {
		s.responses.DecodeError(w, r, err)
		return
	}
	if req.MessageID == "" || len(req.ContentSHA256) != 64 || len(req.ReferenceID) > 128 {
		s.responses.FailReason(w, wire.ApiErrorCodeInvalidRequest, "message_id and content_sha256 are required")
		return
	}
	ctx := r.Context()
	sessionID := chi.URLParam(r, "id")
	if _, err := s.SessionStore.Get(ctx, sessionID); err != nil {
		if errors.Is(err, store.ErrSessionNotFound) {
			s.responses.Fail(w, wire.ApiErrorCodeSessionNotFound, "chat not found")
			return
		}
		s.responses.InternalError(w, r, err)
		return
	}
	caller := requestscope.Caller(r)
	visibilityOnly := req.ReferenceID == ""
	result, err := s.Sessions.Runner.Transcript.ResolveNavigation(
		ctx,
		sessionID,
		req,
		func(ctx context.Context, p *project.Project, msg wire.Message, refs []wire.NavigationReference) ([]wire.NavigationReference, error) {
			return s.ResolveNavigationWorkspace(ctx, caller, sessionID, p, msg, refs, visibilityOnly)
		},
	)
	switch {
	case errors.Is(err, transcript.ErrNavigationCandidateInvalid):
		s.responses.FailReason(w, wire.ApiErrorCodeInvalidRequest, "candidate_index must select a stored ambiguous reference")
		return
	case errors.Is(err, transcript.ErrNavigationMessageNotProse):
		s.responses.FailReason(w, wire.ApiErrorCodeInvalidRequest, "only visible assistant messages carry navigation references")
		return
	case errors.Is(err, store.ErrNavigationContentChanged):
		s.responses.Fail(w, wire.ApiErrorCodeMessageReferencesChanged, "message changed before its references resolved")
		return
	case errors.Is(err, store.ErrMessageNotFound):
		s.responses.Fail(w, wire.ApiErrorCodeMessageNotFound, "That message is not in this chat.")
		return
	case errors.Is(err, transcript.ErrNavigationUnchecked):
		s.responses.Logger.WarnContext(ctx, "message link could not be opened", "session_id", sessionID, "message_id", req.MessageID, "error", err)
		s.responses.Fail(w, wire.ApiErrorCodeSourceUnavailable, "This file could not be read.")
		return
	case err != nil:
		s.responses.InternalError(w, r, err)
		return
	}
	httpio.WriteJSON(w, http.StatusOK, result)
}

func (s *Navigation) ResolveNavigationWorkspace(
	ctx context.Context,
	person people.Person,
	sessionID string,
	p *project.Project,
	msg wire.Message,
	refs []wire.NavigationReference,
	visibilityOnly ...bool,
) ([]wire.NavigationReference, error) {
	trackOnOpen := len(visibilityOnly) == 0 || !visibilityOnly[0]
	out := append(make([]wire.NavigationReference, 0, len(refs)), refs...)
	groups := map[string][]int{}
	for i, ref := range refs {
		if ref.Status == wire.NavigationAmbiguous {
			continue
		}
		jobID := ref.WorkerID
		if p != nil && p.Outside.ID != "" && ref.RootID == p.Outside.ID {
			jobID = ""
		} else if jobID == "" && (ref.Status == wire.NavigationPending || ref.WorkspaceKey != "") {
			jobID = msg.WorkerID
		}
		groups[jobID] = append(groups[jobID], i)
	}
	var unread []error
	for jobID, positions := range groups {
		batch := make([]wire.NavigationReference, 0, len(positions))
		for _, position := range positions {
			batch = append(batch, refs[position])
		}
		resolved, err := s.resolveNavigationJob(ctx, person, sessionID, p, jobID, batch, trackOnOpen)
		unread = append(unread, err)
		for i, position := range positions {
			out[position] = resolved[i]
		}
	}
	return out, errors.Join(unread...)
}

// ResolveNavigationJob resolves navigation references for jobID using live
// intent (no rebuild, no retention touch) and session-family membership.
func (s *Navigation) ResolveNavigationJob(
	ctx context.Context,
	person people.Person,
	sessionID string,
	p *project.Project,
	jobID string,
	refs []wire.NavigationReference,
) ([]wire.NavigationReference, error) {
	return s.resolveNavigationJob(ctx, person, sessionID, p, jobID, refs, true)
}

func (s *Navigation) resolveNavigationJob(
	ctx context.Context,
	person people.Person,
	sessionID string,
	p *project.Project,
	jobID string,
	refs []wire.NavigationReference,
	trackOnOpen bool,
) ([]wire.NavigationReference, error) {
	if jobID == "" {
		if !trackOnOpen {
			return s.sourceWorkspace.ResolveNavigationPathsForVisibility(ctx, p, sourcebranch.Trunk, sessionID, refs)
		}
		return s.sourceWorkspace.ResolveNavigationPaths(ctx, p, sourcebranch.Trunk, sessionID, refs)
	}
	unavailable := func(workspaceKey string, reason wire.NavigationUnavailableReason) []wire.NavigationReference {
		out := append(make([]wire.NavigationReference, 0, len(refs)), refs...)
		for i := range out {
			out[i].Status = wire.NavigationUnavailable
			out[i].UnavailableReason = reason
			out[i].Deleted = false
			out[i].WorkerID = jobID
			out[i].WorkspaceKey = workspaceKey
			out[i].Incarnation = ""
			out[i].CheckpointID = ""
			out[i].Candidates = nil
		}
		return out
	}
	if s.Workers == nil {
		return unavailable("", ""), nil
	}
	task, ok, err := s.Workers.ReadTask(ctx, jobID)
	if err != nil {
		return refs, fmt.Errorf("read worker %s: %w", jobID, err)
	}
	if !ok || task == nil || task.ProjectID != p.ID {
		return unavailable("", ""), nil
	}
	// Reviewer jobs resolve to their subject checkpoint, never to the project.
	if subjectID := strings.TrimSpace(task.ReviewOf); subjectID != "" {
		return s.resolveReviewerNavigation(ctx, p, subjectID, refs, unavailable)
	}
	// Shared-scope workers resolve against the project trunk.
	if !task.EffectiveScope().IsWrite() {
		out, err := s.sourceWorkspace.ResolveNavigationPaths(ctx, p, sourcebranch.Trunk, sessionID, refs)
		for i := range out {
			out[i].WorkerID = ""
			out[i].WorkspaceKey = ""
			out[i].Incarnation = ""
			out[i].UnavailableReason = ""
			out[i].CheckpointID = ""
			for j := range out[i].Candidates {
				out[i].Candidates[j].WorkerID = ""
				out[i].Candidates[j].WorkspaceKey = ""
				out[i].Candidates[j].Incarnation = ""
				out[i].Candidates[j].CheckpointID = ""
			}
		}
		return out, err
	}
	if s.WorkerWorkspaces == nil {
		return unavailable("", ""), nil
	}
	resolved, _, err := s.WorkerWorkspaces.ResolveForJob(ctx, person, p.ID, sessionID, jobID)
	if err != nil {
		var fault *workerworkspace.Fault
		if errors.As(err, &fault) {
			key := workeridentity.WorkspaceKey(p.ID, task.WorkerRecordID, task.ID)
			switch fault.Kind {
			case workerworkspace.FaultCleared:
				return unavailable(key, wire.NavigationUnavailableReasonWorkspaceCleared), nil
			case workerworkspace.FaultGone:
				return unavailable(key, wire.NavigationUnavailableReasonWorkspaceGone), nil
			case workerworkspace.FaultVolumeUnavailable:
				return unavailable(key, wire.NavigationUnavailableReasonVolumeUnavailable), nil
			case workerworkspace.FaultReplaced:
				return unavailable(key, ""), nil
			case workerworkspace.FaultNotFound:
				return unavailable("", ""), nil
			case workerworkspace.FaultUnavailable:
				return refs, err
			}
		}
		return refs, err
	}
	defer resolved.Release()

	scoped, err := navigationProjectFromRootMap(p, resolved.RootMap)
	if err != nil {
		return unavailable(resolved.Descriptor.WorkspaceKey, ""), nil
	}
	branch, err := sourcebranch.ForWorker(resolved.BindingJobID)
	if err != nil {
		return unavailable(resolved.Descriptor.WorkspaceKey, ""), nil
	}
	out, err := s.sourceWorkspace.ResolveNavigationPaths(ctx, scoped, branch, sessionID, refs)
	for i := range out {
		out[i].WorkerID = jobID
		out[i].WorkspaceKey = resolved.Descriptor.WorkspaceKey
		out[i].Incarnation = resolved.Incarnation
		out[i].UnavailableReason = ""
		out[i].CheckpointID = ""
		out[i].Deleted = false
		for j := range out[i].Candidates {
			out[i].Candidates[j].WorkerID = jobID
			out[i].Candidates[j].WorkspaceKey = resolved.Descriptor.WorkspaceKey
			out[i].Candidates[j].Incarnation = resolved.Incarnation
			out[i].Candidates[j].CheckpointID = ""
		}
	}
	return out, err
}

func (s *Navigation) resolveReviewerNavigation(
	ctx context.Context,
	p *project.Project,
	subjectID string,
	refs []wire.NavigationReference,
	unavailable func(workspaceKey string, reason wire.NavigationUnavailableReason) []wire.NavigationReference,
) ([]wire.NavigationReference, error) {
	subject, ok, err := s.Workers.ReadTask(ctx, subjectID)
	if err != nil {
		return refs, fmt.Errorf("read worker %s: %w", subjectID, err)
	}
	if !ok || subject == nil || subject.ProjectID != p.ID {
		return unavailable("", ""), nil
	}
	_, cpID, hasCP, err := workspace.ReadBranchCheckpoint(subject.WorkspaceRoot)
	if err != nil {
		return refs, err
	}
	if !hasCP || strings.TrimSpace(cpID) == "" {
		return unavailable("", ""), nil
	}
	primaryRootID := ""
	for _, r := range p.Roots {
		if r.IsPrimary {
			primaryRootID = r.ID
			break
		}
	}
	out := append(make([]wire.NavigationReference, 0, len(refs)), refs...)
	for i := range out {
		out[i].Status = wire.NavigationResolved
		out[i].UnavailableReason = ""
		out[i].Deleted = false
		out[i].WorkerID = subject.ID
		out[i].WorkspaceKey = ""
		out[i].Incarnation = ""
		out[i].CheckpointID = cpID
		out[i].Candidates = nil
		if out[i].RootID == "" {
			out[i].RootID = primaryRootID
		}
		if out[i].EntryKind == "" {
			out[i].EntryKind = wire.NavigationEntryKindFile
		}
	}
	return out, nil
}

func navigationProjectFromRootMap(p *project.Project, rootMap []projectroot.RootRef) (*project.Project, error) {
	if p == nil || len(rootMap) == 0 {
		return nil, errors.New("worker workspace has no roots")
	}
	attached := make(map[string]bool, len(p.Roots))
	for _, r := range p.Roots {
		attached[r.ID] = true
	}
	scoped := *p
	scoped.Outside = project.Root{}
	scoped.Roots = make([]project.Root, 0, len(rootMap))
	for _, r := range rootMap {
		if !attached[r.ID] {
			continue
		}
		scoped.Roots = append(scoped.Roots, project.Root{
			ID:        r.ID,
			Path:      r.Path,
			Label:     r.Label,
			Variable:  r.Variable,
			IsPrimary: r.IsPrimary,
		})
	}
	if len(scoped.Roots) == 0 {
		return nil, errors.New("worker workspace has no attached roots")
	}
	return &scoped, nil
}
