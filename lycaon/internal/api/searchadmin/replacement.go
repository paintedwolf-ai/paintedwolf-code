package searchadmin

import (
	"errors"
	"net/http"
	"slices"
	"strings"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/api/httpio"
	"github.com/lycaon/lycaon/internal/projectsource"
	"github.com/lycaon/lycaon/internal/search"
	wire "github.com/lycaon/lycaon/pkg/api"
)

func (s *Handler) HandlePreviewSearchReplacement(w http.ResponseWriter, r *http.Request) {
	var req wire.SearchReplacePreviewRequest
	if err := httpio.DecodeJSON(w, r, &req); err != nil {
		s.responses.DecodeError(w, r, err)
		return
	}
	query := strings.TrimSpace(req.Query)
	if query == "" {
		s.responses.Fail(w, wire.ApiErrorCodeInvalidRequest, "query is required")
		return
	}
	origin := strings.TrimSpace(req.OriginProjectID)
	compileCtx := s.searchCompileContext(r.Context(), origin)
	if origin != "" {
		compileCtx.AttachedProjectIDs = func() ([]string, error) {
			return []string{origin}, nil
		}
	}
	compileCtx.IncludeDependencies = req.IncludeDependencies
	compileCtx.Flags = matchFlagsFromReplacePreview(req)
	plan, err := search.CompileQuery(query, compileCtx)
	if err != nil {
		s.writeSearchError(w, r, err)
		return
	}
	if plan.Code == nil || !plan.Code.Lines {
		s.responses.Fail(w, wire.ApiErrorCodeInvalidRequest, "replacement requires a content search query")
		return
	}
	roots := replaceRoots(origin, plan.Code.PathRoots)
	result, err := search.PreviewReplace(r.Context(), search.ReplacePreviewRequest{
		IncludeDependencies: req.IncludeDependencies,
		Query:               plan.Code.Query,
		Replacement:         req.Replacement,
		Flags:               compileCtx.Flags,
		Roots:               roots,
		ExcludeDirs:         append([]string(nil), plan.Code.LineExcludeDirs...),
		Drafts:              s.authorizedCodeDrafts(r),
	})
	if err != nil {
		s.writeSearchError(w, r, err)
		return
	}
	files := make([]wire.SearchReplaceFilePreview, 0, len(result.Files))
	for _, f := range result.Files {
		hunks := make([]wire.SearchReplaceHunk, 0, len(f.Hunks))
		for _, h := range f.Hunks {
			hunks = append(hunks, wire.SearchReplaceHunk{
				Line: h.Line, EndLine: h.EndLine,
				Before: h.Before, After: h.After,
				Context: h.Context,
			})
		}
		files = append(files, wire.SearchReplaceFilePreview{
			RootID: f.RootID, Path: f.Path, SHA256: f.SHA256, Hunks: hunks,
		})
	}
	httpio.WriteJSON(w, http.StatusOK, wire.SearchReplacePreviewResponse{
		State: wire.SearchReplacePreviewState(result.State), Files: files, Truncated: result.Truncated, Issues: searchIssuesWire(result.Issues),
	})
}

func (s *Handler) HandleApplySearchReplacement(w http.ResponseWriter, r *http.Request) {
	var req wire.SearchReplaceApplyRequest
	if err := httpio.DecodeJSON(w, r, &req); err != nil {
		s.responses.DecodeError(w, r, err)
		return
	}
	query := strings.TrimSpace(req.Query)
	if query == "" {
		s.responses.Fail(w, wire.ApiErrorCodeInvalidRequest, "query is required")
		return
	}
	operationID, err := uuid.Parse(strings.TrimSpace(req.OperationID))
	if err != nil {
		s.responses.Fail(w, wire.ApiErrorCodeInvalidRequest, "operation_id must be a UUID")
		return
	}
	origin := strings.TrimSpace(req.OriginProjectID)
	if origin == "" {
		s.responses.Fail(w, wire.ApiErrorCodeInvalidRequest, "origin_project_id is required")
		return
	}
	p, err := s.projectRegistry.Get(r.Context(), origin)
	if err != nil {
		s.responses.Fail(w, wire.ApiErrorCodeProjectNotFound, "project not found")
		return
	}
	compileCtx := s.searchCompileContext(r.Context(), origin)
	compileCtx.AttachedProjectIDs = func() ([]string, error) {
		return []string{origin}, nil
	}
	compileCtx.Flags = matchFlagsFromReplaceApply(req)
	plan, err := search.CompileQuery(query, compileCtx)
	if err != nil {
		s.writeSearchError(w, r, err)
		return
	}
	if plan.Code == nil || !plan.Code.Lines {
		s.responses.Fail(w, wire.ApiErrorCodeInvalidRequest, "replacement requires a content search query")
		return
	}
	if plan.Scope != search.ScopeGlobal && !slices.ContainsFunc(plan.Code.PathRoots, func(root search.CodeRoot) bool {
		return root.ProjectID == origin
	}) {
		s.responses.Fail(w, wire.ApiErrorCodeInvalidRequest, "replacement query must target the origin project")
		return
	}
	files := make([]search.ReplaceApplyFile, 0, len(req.Files))
	for _, f := range req.Files {
		files = append(files, search.ReplaceApplyFile{
			RootID: f.RootID, Path: f.Path, SHA256: f.SHA256, HunkIndexes: f.Hunks,
		})
	}
	replacement := replacementRun{handler: s, project: p, operationID: operationID, input: req, files: files,
		query: plan.Code.Query, flags: compileCtx.Flags}
	replacement.sessionID, replacement.turn = s.chatAffiliation(r)
	result, err := replacement.apply(r.Context())
	if err != nil {
		if s.writeSearchQueryError(w, err) {
			return
		}
		if errors.Is(err, projectsource.ErrSourceBusy) || errors.Is(err, projectsource.ErrSourceMutationConflict) ||
			errors.Is(err, projectsource.ErrSourceMutationDiverged) || errors.Is(err, projectsource.ErrSourceWriteConflict) ||
			errors.Is(err, projectsource.ErrSourceNotFound) || errors.Is(err, projectsource.ErrSourcePathDenied) {
			s.writeSourceError(w, r, err)
			return
		}
		s.responses.InternalError(w, r, err)
		return
	}
	httpio.WriteJSON(w, http.StatusOK, result)
}

func replaceRoots(originProjectID string, planRoots []search.CodeRoot) []search.CodeRoot {
	origin := strings.TrimSpace(originProjectID)
	return slices.DeleteFunc(slices.Clone(planRoots), func(root search.CodeRoot) bool {
		return origin != "" && root.ProjectID != origin
	})
}
