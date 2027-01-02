package editoradmin

import (
	"errors"
	"net/http"
	"regexp"
	"slices"
	"strings"

	"github.com/google/uuid"

	"github.com/lycaon/lycaon/internal/api/httpio"
	"github.com/lycaon/lycaon/internal/api/refusal"
	"github.com/lycaon/lycaon/internal/api/requestscope"
	"github.com/lycaon/lycaon/internal/viewstate"
	wire "github.com/lycaon/lycaon/pkg/api"
)

// HandleReplaceProjectView records what one of the caller's windows shows of the project.
func (s *Handler) HandleReplaceProjectView(w http.ResponseWriter, r *http.Request) {
	var req wire.ReplaceProjectViewRequest
	var raw map[string]any
	if err := httpio.DecodeJSONWithRaw(w, r, &req, &raw); err != nil {
		s.responses.DecodeError(w, r, err)
		return
	}
	if !s.responses.RequireJSONObjectKeys(w, raw, "client_id", "focused", "editor", "preview", "diff", "folder", "search", "findings") {
		return
	}
	if field, reason := invalidProjectView(req); field != "" {
		s.responses.InvalidField(w, field, reason)
		return
	}
	p, ok := requestscope.ProjectByURLID(s.ProjectRegistry, s.responses, w, r)
	if !ok {
		return
	}
	err := s.ProjectViews.Replace(p.ID, requestscope.Caller(r).ID, req)
	if errors.Is(err, viewstate.ErrClientIdentity) {
		s.responses.Refuse(w, refusal.WindowIdentityMismatch{})
		return
	}
	if err != nil {
		s.responses.InternalError(w, r, err)
		return
	}
	if s.OnViewReplaced != nil {
		s.OnViewReplaced(r.Context())
	}
	w.WriteHeader(http.StatusNoContent)
}

func invalidProjectView(req wire.ReplaceProjectViewRequest) (field, reason string) {
	validID := func(id string) bool { _, err := uuid.Parse(id); return err == nil }
	validIncarnation := func(inc string) bool { return strings.TrimSpace(inc) != "" && len(inc) <= 128 }
	validPath := func(path string) bool {
		return path != "" && len(path) <= 4096 && !strings.HasPrefix(path, "/") && !strings.Contains("/"+path+"/", "/../")
	}
	validSelection := func(sel *wire.ViewSelection) bool {
		return sel == nil || (sel.StartLine >= 1 && sel.EndLine >= sel.StartLine)
	}
	location := func(rootID, path string, line int) bool { return validID(rootID) && validPath(path) && line >= 0 }
	invalidWorkerQual := func(prefix string, p *wire.ViewReportPath) (string, string) {
		if p == nil || (p.WorkspaceKey == "" && p.Incarnation == "") {
			return "", ""
		}
		if !validID(p.WorkspaceKey) {
			return prefix + ".workspace_key", "must be a workspace identity"
		}
		if !validIncarnation(p.Incarnation) {
			return prefix + ".incarnation", "is required and at most 128 characters"
		}
		return "", ""
	}
	switch {
	case strings.TrimSpace(req.ClientID) == "" || len(req.ClientID) > 256:
		return "client_id", "is required and at most 256 characters"
	case req.Editor != nil && !validID(req.Editor.DocumentID):
		return "editor.document_id", "must be a document identity"
	case req.Preview != nil && !validID(req.Preview.WorkspaceKey):
		return "preview.workspace_key", "must be a workspace identity"
	case req.Preview != nil && !validIncarnation(req.Preview.Incarnation):
		return "preview.incarnation", "is required and at most 128 characters"
	case req.Preview != nil && !location(req.Preview.RootID, req.Preview.Path, 0):
		return "preview", "must name a root and a relative path"
	case req.Preview != nil && !validSelection(req.Preview.Selection):
		return "preview.selection", "must have valid line bounds"
	case req.Diff != nil && !location(req.Diff.RootID, req.Diff.Path, 0):
		return "diff", "must name a root and a relative path"
	case req.Folder != nil && !location(req.Folder.RootID, req.Folder.Path, 0):
		return "folder", "must name a root and a relative path"
	case req.Search != nil && (strings.TrimSpace(req.Search.Query) == "" || len(req.Search.Query) > 1024):
		return "search.query", "is required and at most 1024 bytes"
	case req.Search != nil && req.Search.Hit != nil && !location(req.Search.Hit.RootID, req.Search.Hit.Path, req.Search.Hit.Line):
		return "search.hit", "must name a root, a relative path and a line"
	case len(req.Findings) > 8:
		return "findings", "holds at most 8 findings"
	}
	if field, reason := invalidWorkerQual("diff", req.Diff); field != "" {
		return field, reason
	}
	if field, reason := invalidWorkerQual("folder", req.Folder); field != "" {
		return field, reason
	}
	for _, f := range req.Findings {
		if f.Fingerprint == "" || len(f.Fingerprint) > 256 || !validRuleID(f.RuleID) || !slices.Contains(wire.AllFindingLevelValues(), f.Level) {
			return "findings", "each needs a fingerprint, a rule and a level"
		}
		if f.Location != nil && !location(f.Location.RootID, f.Location.Path, f.Location.Line) {
			return "findings", "a location must name a root, a relative path and a line"
		}
	}
	return "", ""
}

var ruleIDPattern = regexp.MustCompile(`^[a-zA-Z0-9_.:/-]{1,128}$`)

func validRuleID(id string) bool { return ruleIDPattern.MatchString(id) }
