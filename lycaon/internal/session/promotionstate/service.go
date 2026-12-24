package promotionstate

import (
	"sync"

	"github.com/lycaon/lycaon/internal/overlayplan"
	"github.com/lycaon/lycaon/internal/scopedstore"
)

type Service struct {
	mu          sync.Mutex
	planSources PlanSources
	judge       Judge
	compose     Compose
	storedPaths scopedstore.LRU[map[storedKey][]overlayplan.Path]
}

func New() *Service { return &Service{} }
func (s *Service) Forget(sessionID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.storedPaths.Delete(sessionID)
}
