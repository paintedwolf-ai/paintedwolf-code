package api

import (
	"net/http"

	"github.com/lycaon/lycaon/internal/api/httpio"
	"github.com/lycaon/lycaon/internal/enginework"
	"github.com/lycaon/lycaon/internal/workcount"
)

// Waits operations make by design, per run. A complete-budget search drains
// its root's file watcher once so pending changes are in what it reads. A
// provider write that changes a provider's endpoint or credential lists that
// provider's models once, so the configuration it returns is usable; other
// providers' listings are served as they stand.
func init() {
	workcount.DeclareWait(operationSearch.ID, workcount.WaitWatcherSettle, 1)
	for _, operation := range []generatedOperation{operationCreateProvider, operationUpdateProvider, operationReplaceProviderCredential} {
		workcount.DeclareWait(operation.ID, workcount.WaitDiscoveryFetch, 1)
	}
}

func (s *Server) handleGetEngineWork(w http.ResponseWriter, _ *http.Request) {
	httpio.WriteJSON(w, http.StatusOK, enginework.Read())
}
