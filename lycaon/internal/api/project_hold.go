package api

import (
	"net/http"
	"strings"

	"github.com/go-chi/chi/v5"

	"github.com/lycaon/lycaon/internal/api/requestscope"
)

// holdProject wraps a handler that writes to the folders or stored files of the
// project its route names, which it holds meanwhile. The turns of its chats go on
// beside it. A change of the project itself refuses it, and a detach waits for it.
func (s *Server) holdProject(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		s.serveHolding(w, r, strings.TrimSpace(chi.URLParam(r, "id")), next)
	}
}

// holdChatProject is holdProject for a route that names a chat.
func (s *Server) holdChatProject(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		chat, ok := requestscope.Session(s.sessionStore, &s.responses, w, r, strings.TrimSpace(chi.URLParam(r, "id")))
		if ok {
			s.serveHolding(w, r, chat.ProjectID, next)
		}
	}
}

func (s *Server) serveHolding(w http.ResponseWriter, r *http.Request, projectID string, next http.HandlerFunc) {
	release := requestscope.BeginRuntime(s.mutationGate, &s.responses, w, r, projectID)
	if release == nil {
		return
	}
	defer release()
	next(w, r)
}
