package transcript

import (
	"context"
	"errors"
	"fmt"
	"log/slog"

	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/pkg/api"
)

var (
	ErrNavigationCandidateInvalid = errors.New("invalid navigation candidate")
	// ErrNavigationMessageNotProse: only visible assistant prose carries navigation references.
	ErrNavigationMessageNotProse = errors.New("message is not visible assistant prose")
	// ErrNavigationUnchecked: an opened reference has no answer, which is not a refusal.
	ErrNavigationUnchecked = errors.New("navigation reference could not be checked")
)

// ResolveNavigation answers one opened reference, or checks every unsettled one
// when req names none. An opened reference that could not be checked is an error;
// a checked one keeps its stored state and is checked again with the next request.
func (m *Service) ResolveNavigation(ctx context.Context, sessionID string, req api.ResolveMessageNavigationRequest, resolve func(context.Context, *project.Project, api.Message, []api.NavigationReference) ([]api.NavigationReference, error)) (api.MessageNavigationResponse, error) {
	msg, err := m.transcriptStore.GetMessage(ctx, sessionID, req.MessageID)
	if err != nil {
		return api.MessageNavigationResponse{}, err
	}
	hash := store.NavigationContentHash(msg.Content)
	if req.ContentSHA256 != hash {
		return api.MessageNavigationResponse{}, store.ErrNavigationContentChanged
	}
	if msg.Role != api.MessageRoleAssistant || msg.Visibility == api.MessageVisibilityInternal {
		return api.MessageNavigationResponse{}, ErrNavigationMessageNotProse
	}
	sess, err := m.sessionStore.Get(ctx, sessionID)
	if err != nil {
		return api.MessageNavigationResponse{}, err
	}
	p, err := m.projects.Get(ctx, sess.ProjectID)
	if err != nil {
		return api.MessageNavigationResponse{}, err
	}
	refs := msg.NavigationRefs
	if req.ReferenceID != "" {
		refs = nil
		for _, ref := range msg.NavigationRefs {
			if ref.ID == req.ReferenceID {
				refs = append(refs, ref)
				break
			}
		}
	}
	if req.CandidateIndex != nil {
		if len(refs) != 1 || req.ReferenceID == "" || refs[0].Status != api.NavigationAmbiguous || *req.CandidateIndex < 0 || *req.CandidateIndex >= len(refs[0].Candidates) {
			return api.MessageNavigationResponse{}, ErrNavigationCandidateInvalid
		}
		ref := refs[0]
		target := ref.Candidates[*req.CandidateIndex]
		if target.ProjectID != sess.ProjectID {
			return api.MessageNavigationResponse{}, ErrNavigationCandidateInvalid
		}
		ref.ProjectID, ref.RootID, ref.Path, ref.EntryKind, ref.WorkerID = target.ProjectID, target.RootID, target.Path, target.EntryKind, target.WorkerID
		ref.WorkspaceKey, ref.Incarnation, ref.CheckpointID = target.WorkspaceKey, target.Incarnation, target.CheckpointID
		ref.FileID, ref.LocationID, ref.Status, ref.Candidates = target.FileID, target.LocationID, api.NavigationResolved, nil
		refs = []api.NavigationReference{ref}
	}
	scopedRoots, err := m.Workspace.Roots(ctx, sess)
	if err != nil {
		return api.MessageNavigationResponse{}, err
	}
	scoped := *p
	scoped.Roots = nil
	for _, root := range scopedRoots {
		scoped.Roots = append(scoped.Roots, project.Root{ID: root.ID, Label: root.Label, Variable: root.Variable, Path: root.Path, IsPrimary: root.IsPrimary})
	}
	if req.ReferenceID != "" {
		if refs, err = resolve(ctx, &scoped, msg, refs); err != nil {
			return api.MessageNavigationResponse{}, fmt.Errorf("%w: %w", ErrNavigationUnchecked, err)
		}
	} else {
		positions := []int{}
		toVerify := []api.NavigationReference{}
		for i, ref := range refs {
			isOutside := scoped.Outside.ID != "" && ref.RootID == scoped.Outside.ID
			noAnchorUnavailable := ref.Status == api.NavigationUnavailable && ref.FileID == "" && ref.LocationID == ""
			if ref.Status == api.NavigationPending || (isOutside && ref.Status != api.NavigationAmbiguous && !noAnchorUnavailable) {
				positions = append(positions, i)
				toVerify = append(toVerify, ref)
			}
		}
		resolved, err := resolve(ctx, &scoped, msg, toVerify)
		if ended := ctx.Err(); ended != nil {
			return api.MessageNavigationResponse{}, ended
		}
		if err != nil {
			slog.WarnContext(ctx, "message links left unchecked", "session_id", sessionID, "message_id", req.MessageID, "error", err)
		}
		refs = append([]api.NavigationReference{}, refs...)
		for i, position := range positions {
			updated := resolved[i]
			// Location-only references must stay unbound in stored metadata so a
			// later rename reports missing rather than following a newly minted ID.
			if refs[position].FileID == "" {
				updated.FileID = ""
			}
			refs[position] = updated
		}
	}

	out := api.MessageNavigationResponse{ContentSHA256: hash, References: refs}
	if req.ReferenceID == "" {
		stored, err := m.transcriptStore.PatchMessageNavigation(ctx, sessionID, req.MessageID, hash, msg.NavigationRefs, refs)
		if err != nil {
			return out, err
		}
		out.References = stored.NavigationRefs
	}
	return out, nil
}
