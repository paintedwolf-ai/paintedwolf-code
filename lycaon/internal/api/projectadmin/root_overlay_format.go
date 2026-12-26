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

// HandleCreateProjectRootOverlayFormat writes the current overlay_format marker
// for a project root through settingsoverlay.EnsureCurrentFormat.
func (s *Roots) HandleCreateProjectRootOverlayFormat(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(chi.URLParam(r, "id"))
	rootID := strings.TrimSpace(chi.URLParam(r, "root_id"))
	p, ok := s.Projects.requireProject(w, r, id)
	if !ok {
		return
	}
	if s.Sessions != nil && s.Sessions.Store != nil {
		p, ok = requestscope.ProjectForRequest(s.Sessions.Store, s.responses, w, r, p)
		if !ok {
			return
		}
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
	if err := settingsoverlay.EnsureCurrentFormat(target.Path); err != nil {
		if s.responses.OverlayFormatError(w, project.LocateFormatError(err, p.ID, project.RootRefsFrom(p))) {
			return
		}
		s.responses.InternalError(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
