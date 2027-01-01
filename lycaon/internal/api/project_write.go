package api

import (
	"net/http"
	"strings"

	"github.com/go-chi/chi/v5"
	"github.com/lycaon/lycaon/internal/api/requestscope"
)

// registerProjectWrite registers an operation that writes to a project's folders or to
// its stored files and takes the project for that time. Turns of other chats go on
// beside it. A change of the project itself refuses it, and a detach waits for it.
func (s *Server) registerProjectWrite(r chi.Router, operation generatedOperation, handler http.HandlerFunc) {
	ofChat := strings.HasPrefix(operation.Path, "/v1/sessions/{id}/")
	if !ofChat && !strings.HasPrefix(operation.Path, "/v1/projects/{id}/") {
		panic("project write names no project: " + operation.Path)
	}
	s.registerV1Operation(r, operation, func(w http.ResponseWriter, r *http.Request) {
		projectID := strings.TrimSpace(chi.URLParam(r, "id"))
		if ofChat {
			chat, ok := requestscope.Session(s.sessionStore, &s.responses, w, r, projectID)
			if !ok {
				return
			}
			projectID = chat.ProjectID
		}
		release := requestscope.BeginRuntime(s.mutationGate, &s.responses, w, r, projectID)
		if release == nil {
			return
		}
		defer release()
		handler(w, r)
	})
}
