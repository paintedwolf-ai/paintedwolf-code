package history

import (
	"errors"
	"sync"

	"github.com/lycaon/lycaon/internal/scopedstore"
)

// AdoptionReason says why a compaction generation was written.
type AdoptionReason string

const (
	// AdoptionBudget: the session's estimated budget reached its compaction trigger.
	AdoptionBudget AdoptionReason = "budget"
	// AdoptionRowPressure: canonical rows exceeded the bounded tail, or more
	// canonical pages remained to cover.
	AdoptionRowPressure AdoptionReason = "row_pressure"
	// AdoptionOversizedChunk: oversized chunks were reduced while the session
	// stayed below its trigger.
	AdoptionOversizedChunk AdoptionReason = "oversized_chunk"
	// AdoptionSynthesis: a model summary replaced the current view.
	AdoptionSynthesis AdoptionReason = "synthesis"
	// AdoptionManual: compaction was requested explicitly.
	AdoptionManual AdoptionReason = "manual"
)

// Adoption is one written compaction generation and the facts its reason
// rests on.
type Adoption struct {
	Generation int
	Reason     AdoptionReason
	// BudgetTokens is the session budget estimate the decision used, against
	// TriggerTokens.
	BudgetTokens  int
	TriggerTokens int
	// Rows is the canonical page's row count against the tail's MaxRows;
	// MorePages reports canonical rows beyond this page.
	Rows, MaxRows   int
	MorePages       bool
	ChunksCompacted int
	TokensBefore    int
	TokensAfter     int
}

var errAdoptionReasonMissing = errors.New("compaction generation has no adoption reason")

// recentAdoptionLimit bounds the adoptions kept per session.
const recentAdoptionLimit = 16

type adoptionLog struct {
	mu       sync.Mutex
	sessions scopedstore.LRU[[]Adoption]
}

func (l *adoptionLog) record(sessionID string, a Adoption) {
	l.mu.Lock()
	defer l.mu.Unlock()
	prior, _ := l.sessions.Load(sessionID)
	keep := prior[max(0, len(prior)+1-recentAdoptionLimit):]
	list := make([]Adoption, 0, len(keep)+1)
	list = append(list, keep...)
	l.sessions.Store(sessionID, append(list, a))
}

func (l *adoptionLog) forget(sessionID string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.sessions.Delete(sessionID)
}

// Adoptions returns the session's recent adoptions written by this service,
// oldest first.
func (m *Service) Adoptions(sessionID string) []Adoption {
	if m == nil {
		return nil
	}
	m.adoptions.mu.Lock()
	defer m.adoptions.mu.Unlock()
	list, _ := m.adoptions.sessions.Load(sessionID)
	return append([]Adoption(nil), list...)
}
