package history

import (
	"errors"
	"sync"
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
	mu        sync.Mutex
	bySession map[string][]Adoption
}

func (l *adoptionLog) record(sessionID string, a Adoption) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.bySession == nil {
		l.bySession = map[string][]Adoption{}
	}
	list := append(l.bySession[sessionID], a)
	if over := len(list) - recentAdoptionLimit; over > 0 {
		list = append([]Adoption(nil), list[over:]...)
	}
	l.bySession[sessionID] = list
}

func (l *adoptionLog) forget(sessionID string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	delete(l.bySession, sessionID)
}

// Adoptions returns the session's recent adoptions written by this service,
// oldest first.
func (m *Service) Adoptions(sessionID string) []Adoption {
	if m == nil {
		return nil
	}
	m.adoptions.mu.Lock()
	defer m.adoptions.mu.Unlock()
	return append([]Adoption(nil), m.adoptions.bySession[sessionID]...)
}
