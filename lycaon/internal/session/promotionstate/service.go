package promotionstate

import (
	"sync"

	"github.com/lycaon/lycaon/internal/overlayplan"
	"github.com/lycaon/lycaon/internal/scopedstore"
)

type Service struct {
	mu                sync.Mutex
	mergeReconcile    scopedstore.LRU[map[string]struct{}]
	promotePathStatus scopedstore.LRU[*promotePathSessionStore]
	planSources       PlanSources
	storedPaths       scopedstore.LRU[map[storedKey][]overlayplan.Path]
}

func New() *Service { return &Service{} }
func (s *Service) Forget(sessionID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.mergeReconcile.Delete(sessionID)
	s.promotePathStatus.Delete(sessionID)
	s.storedPaths.Delete(sessionID)
}
