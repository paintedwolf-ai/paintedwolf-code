package shell

import (
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"

	"github.com/lycaon/lycaon/internal/recordrelations"
)

// CopyRefusedError reports a refused persistent write after (or combined with)
// reading one or more non-persistable host record relations.
type CopyRefusedError struct {
	Relations []string
	Target    string
}

func (e *CopyRefusedError) Error() string {
	return fmt.Sprintf("refused persistent copy to %s after reading %s", e.Target, strings.Join(e.Relations, ", "))
}

// CopyState tracks non-persistable record reads, untrusted row fetches, and
// latched copy refusals across every connection, prepared statement, and
// cursor of one host invocation.
type CopyState struct {
	mu             sync.Mutex
	nonPersistable map[string]bool
	refusal        *CopyRefusedError
	untrusted      bool
}

// NewCopyState creates one host-invocation copy state shared across all
// connections and statements of that invocation.
func NewCopyState() *CopyState {
	return &CopyState{nonPersistable: map[string]bool{}}
}

// RecordRead records relation in the invocation copy state if it is a
// non-persistable host record relation.
func (cs *CopyState) RecordRead(relation string) {
	if cs == nil || relation == "" {
		return
	}
	rel, ok := recordrelations.Lookup(relation)
	if !ok || rel.Persistable {
		return
	}
	cs.mu.Lock()
	defer cs.mu.Unlock()
	cs.nonPersistable[string(rel.Name)] = true
}

// HasNonPersistable reports whether the invocation has read any
// non-persistable host record relation.
func (cs *CopyState) HasNonPersistable() bool {
	if cs == nil {
		return false
	}
	cs.mu.Lock()
	defer cs.mu.Unlock()
	return len(cs.nonPersistable) > 0
}

// MarkUntrusted latches untrusted output marking for this invocation.
func (cs *CopyState) MarkUntrusted() {
	if cs == nil {
		return
	}
	cs.mu.Lock()
	cs.untrusted = true
	cs.mu.Unlock()
}

// Untrusted reports whether any cursor in this invocation fetched an untrusted
// row with an untrusted column in the statement's read set.
func (cs *CopyState) Untrusted() bool {
	if cs == nil {
		return false
	}
	cs.mu.Lock()
	defer cs.mu.Unlock()
	return cs.untrusted
}

// Refused reports whether this invocation has already triggered a copy
// refusal, along with the first refusal's typed facts.
func (cs *CopyState) Refused() (*CopyRefusedError, bool) {
	if cs == nil {
		return nil, false
	}
	cs.mu.Lock()
	defer cs.mu.Unlock()
	refusal := cs.latched()
	return refusal, refusal != nil
}

// latched returns a copy of the first refusal, or nil. The caller holds mu.
func (cs *CopyState) latched() *CopyRefusedError {
	if cs.refusal == nil {
		return nil
	}
	return &CopyRefusedError{Relations: slices.Clone(cs.refusal.Relations), Target: cs.refusal.Target}
}

// Commit runs commit unless a copy was refused. A refusal waits for a commit
// that has started, so nothing is saved after the refusal.
func (cs *CopyState) Commit(commit func() error) error {
	if cs == nil {
		return commit()
	}
	cs.mu.Lock()
	defer cs.mu.Unlock()
	if refusal := cs.latched(); refusal != nil {
		return classify(RecordsCopyRefused, refusal)
	}
	return commit()
}

// CheckWrite enforces the saved-copy rule for a persistent write target before
// stepping. If the invocation has read (or this statement reads) any
// non-persistable relation, or if a prior refusal already latched, it latches
// the refusal and returns a typed *CopyRefusedError. Each session rolls back
// its own work: the one refused here at once, any other at its next commit.
func (cs *CopyState) CheckWrite(target string, extraNonPersistable []string) error {
	if cs == nil {
		return nil
	}
	cs.mu.Lock()
	defer cs.mu.Unlock()
	for _, name := range extraNonPersistable {
		if rel, ok := recordrelations.Lookup(name); ok && !rel.Persistable {
			cs.nonPersistable[string(rel.Name)] = true
		}
	}
	if cs.refusal == nil && len(cs.nonPersistable) == 0 {
		return nil
	}
	rels := slices.Sorted(maps.Keys(cs.nonPersistable))
	if cs.refusal == nil {
		cs.refusal = &CopyRefusedError{Relations: slices.Clone(rels), Target: target}
	}
	return &CopyRefusedError{Relations: rels, Target: target}
}
