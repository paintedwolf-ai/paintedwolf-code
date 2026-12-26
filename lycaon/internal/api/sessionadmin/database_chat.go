package sessionadmin

import (
	"net/http"

	"github.com/go-chi/chi/v5"
	"github.com/lycaon/lycaon/internal/api/requestscope"
	"github.com/lycaon/lycaon/internal/howl/workspace"
	wire "github.com/lycaon/lycaon/pkg/api"
)

// databaseChat always resolves the caller and recipient again, including a
// retry from a stale tab. A child has no parent's authority by association.
func (s *Lifecycle) databaseChat(w http.ResponseWriter, r *http.Request) (*wire.Session, string, bool) {
	sess, ok := requestscope.Session(s.SessionStore, s.responses, w, r, chi.URLParam(r, "id"))
	if !ok {
		return nil, "", false
	}
	if sess == nil || sess.ParentSessionID != "" || sess.ProjectID == "" || sess.OwnerPersonID == "" || sess.OwnerPersonID != requestscope.Caller(r).ID {
		s.responses.Fail(w, wire.ApiErrorCodeSessionNotFound, "chat not found")
		return nil, "", false
	}
	profile, err := s.Sessions.Profiles.PromptToolProfile(r.Context(), sess)
	if err != nil {
		s.databaseFailure(w, r, workspace.Unreadable(err))
		return nil, "", false
	}
	if profile == "" {
		s.responses.Fail(w, wire.ApiErrorCodeNotFound, "database unavailable")
		return nil, "", false
	}
	return sess, profile, true
}
