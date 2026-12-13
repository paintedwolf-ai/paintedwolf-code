package promptrender

import (
	"sync"

	"github.com/lycaon/lycaon/internal/agentdef"
)

var stockAgentIDsByRevision sync.Map

// stockAgentIDs is the set of agent ids in the stock catalog.
func stockAgentIDs(s *Stock) map[string]bool {
	if s == nil || s.Catalog == nil {
		return nil
	}
	if ids, ok := stockAgentIDsByRevision.Load(s.Catalog.Revision); ok {
		return ids.(map[string]bool)
	}
	agents, err := agentdef.LoadEffectiveWithCatalog(s.Catalog)
	if err != nil {
		return nil
	}
	ids := make(map[string]bool, len(agents))
	for _, a := range agents {
		ids[a.ID] = true
	}
	stockAgentIDsByRevision.Store(s.Catalog.Revision, ids)
	return ids
}
