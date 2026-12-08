package api

import (
	"net/http"

	"github.com/lycaon/lycaon/internal/api/httpio"
	"github.com/lycaon/lycaon/internal/enginework"
)

func (s *Server) handleGetEngineWork(w http.ResponseWriter, _ *http.Request) {
	httpio.WriteJSON(w, http.StatusOK, enginework.Read())
}
