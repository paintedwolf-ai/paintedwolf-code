package sourceapi

import (
	"context"
	"net/http"
	"strings"

	"github.com/google/uuid"

	"github.com/lycaon/lycaon/internal/api/httpio"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/projectsource"
	"github.com/lycaon/lycaon/internal/sourceledger"
	"github.com/lycaon/lycaon/internal/textfile"
	wire "github.com/lycaon/lycaon/pkg/api"
)

// HandleRestoreProjectSourceComparison makes the start of a comparison current.
func (s *Mutations) HandleRestoreProjectSourceComparison(w http.ResponseWriter, r *http.Request) {
	p, release, ok := s.beginProjectSourceMutation(w, r)
	if !ok {
		return
	}
	defer release()
	var req wire.SourceComparisonRestoreRequest
	if err := httpio.DecodeJSON(w, r, &req); err != nil {
		s.responses.DecodeError(w, r, err)
		return
	}
	operationID, err := uuid.Parse(strings.TrimSpace(req.OperationID))
	if err != nil {
		s.responses.FailReason(w, wire.ApiErrorCodeInvalidRequest, "operation_id must be a UUID")
		return
	}
	rootID := strings.TrimSpace(req.RootID)
	if rootID == "" || strings.TrimSpace(req.Path) == "" {
		s.responses.FailReason(w, wire.ApiErrorCodeInvalidRequest, "root_id and path are required")
		return
	}
	// The request's checkout is the one written, so the comparison reads it too.
	if commit := req.Comparison.Commit; commit != nil && commit.WorktreeID != "" {
		s.responses.FailReason(w, wire.ApiErrorCodeInvalidRequest, "select the checkout with the worktree_id query parameter")
		return
	}
	if err := req.Comparison.Validate(); err != nil {
		s.responses.FailReason(w, wire.ApiErrorCodeInvalidRequest, "comparison must name exactly one source")
		return
	}
	comparison, err := s.Comparisons.loadFileComparison(r.Context(), p, req.Comparison, nil)
	if err != nil {
		s.Comparisons.writeComparisonError(w, r, err)
		return
	}
	if !comparison.InRange {
		s.responses.Fail(w, wire.ApiErrorCodeSourceHistoryChanged, "The comparison no longer holds a change to this file. Refresh the list and try again.")
		return
	}
	start, gitObject, err := s.Comparisons.restorableSide(r.Context(), p, comparison.Before)
	if err != nil {
		s.writeRestoreError(w, r, err)
		return
	}
	if start.FileID == "" {
		start.FileID = comparison.FileID
	}
	sessionID, turn := s.Workspace.UserSourceChatAffiliation(r)
	result, err := s.SourceMutations.Versions.Restore(r.Context(), operationID.String(), p, projectsource.SourceVersionRestoreRequest{
		Version: start, GitObject: gitObject, FileID: start.FileID, RootID: rootID,
		Path: req.Path, Base: req.Base, SessionID: sessionID, Turn: turn,
	})
	if err != nil {
		s.writeRestoreError(w, r, err)
		return
	}
	httpio.WriteJSON(w, http.StatusOK, wire.SourceComparisonRestoreResponse{
		PreviousVersionID: result.PreviousVersionID, FileID: result.FileID, RootID: result.RootID,
		Path: result.Path, State: result.State, Sha256: result.SHA256, Changed: result.Changed,
	})
}

// restorableSide reads the exact bytes behind one endpoint of a comparison,
// from the version that retains them or from the repository.
func (s *Comparisons) restorableSide(ctx context.Context, p *project.Project, side sourceledger.ComparisonSide) (sourceledger.RestorableVersion, string, error) {
	if side.VersionID != "" {
		version, err := s.restorableVersion(ctx, p, side.VersionID)
		return version, "", err
	}
	if side.State == wire.SourceVersionStateAbsent {
		return sourceledger.RestorableVersion{ProjectID: p.ID, State: side.State}, "", nil
	}
	if side.GitObject == "" {
		return sourceledger.RestorableVersion{}, "", sourceledger.ErrVersionUnavailable
	}
	rootAbs, _, mapped := s.resolveRootRepoPosition(ctx, p, side.RootID)
	if !mapped {
		return sourceledger.RestorableVersion{}, "", sourceledger.ErrVersionUnavailable
	}
	raw, verified := fetchVerifiedGitBlob(ctx, s.Git.Manager(), rootAbs, side.GitObject)
	if !verified {
		return sourceledger.RestorableVersion{}, "", sourceledger.ErrVersionUnavailable
	}
	return sourceledger.RestorableVersion{
		ProjectID: p.ID, State: wire.SourceVersionStateContent, SHA256: textfile.SHA256(raw), Content: raw,
	}, side.GitObject, nil
}
