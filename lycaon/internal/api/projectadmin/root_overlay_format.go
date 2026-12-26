package projectadmin

import (
	"net/http"
	"strings"

	"github.com/go-chi/chi/v5"
	"github.com/lycaon/lycaon/internal/api/requestscope"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/settingsoverlay"
	wire "github.com/lycaon/lycaon/pkg/api"
)

// HandleCreateProjectRootOverlayFormat creates a missing .paintedwolf/overlay.yaml
// with the current overlay format. It never modifies an existing file.
func (s *Roots) HandleCreateProjectRootOverlayFormat(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(chi.URLParam(r, "id"))
	rootID := strings.TrimSpace(chi.URLParam(r, "root_id"))
	p, ok := s.Projects.requireProject(w, r, id)
	if !ok {
		return
	}
	scope := requestscope.SessionProject{Project: p, Roots: project.RootRefsFrom(p)}
	if s.Projects != nil && s.Projects.SessionStore != nil {
		scope, ok = requestscope.SessionProjectForRequest(s.Projects.SessionStore, s.responses, w, r, p)
		if !ok {
			return
		}
		p = scope.Project
	}
	var target *project.Root
	for i := range p.Roots {
		if p.Roots[i].ID == rootID {
			target = &p.Roots[i]
			break
		}
	}
	if target == nil {
		s.responses.Fail(w, wire.ApiErrorCodeNotFound, "project root not found")
		return
	}
	if err := settingsoverlay.CreateCurrentFormat(target.Path); err != nil {
		if s.responses.OverlayFormatError(w, scope.LocateFormatError(err)) {
			return
		}
		s.responses.InternalError(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
