package tools

import (
	"maps"
	"sync"
)

// AgentReadBases is the set of document revisions one model response may
// edit from: frozen from whole reads completed before its tools run, advanced
// by its own writes whose result is exactly the proposed text.
type AgentReadBases struct {
	mu        sync.Mutex
	revisions map[string]int64
}

// NewAgentReadBases freezes the given document revisions.
func NewAgentReadBases(revisions map[string]int64) *AgentReadBases {
	frozen := make(map[string]int64, len(revisions))
	maps.Copy(frozen, revisions)
	return &AgentReadBases{revisions: frozen}
}

// Forget withdraws the response's basis for a document.
func (b *AgentReadBases) Forget(documentID string) {
	if b == nil {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	delete(b.revisions, documentID)
}

// Basis returns the revision of a document the response may edit from.
func (b *AgentReadBases) Basis(documentID string) (revision int64, ok bool) {
	if b == nil {
		return 0, false
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	revision = b.revisions[documentID]
	return revision, revision > 0
}

// AdvanceBasis lets the response edit a document from a revision it wrote.
func (b *AgentReadBases) AdvanceBasis(documentID string, revision int64) {
	if b == nil || revision <= 0 {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.revisions[documentID] = revision
}
