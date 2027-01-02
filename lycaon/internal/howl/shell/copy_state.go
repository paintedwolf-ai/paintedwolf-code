package shell

import (
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"

	"github.com/lycaon/lycaon/internal/recordrelations"
)

// CopyRefusedError reports a refused copy of one or more non-persistable host
// record relations into a saved table.
type CopyRefusedError struct {
	Relations []string
	Target    string
	// Unseen means that the statement itself reads no such record, and that the
	// host cannot see where its values came from.
	Unseen bool
}

func (e *CopyRefusedError) Error() string {
	return fmt.Sprintf("refused persistent copy to %s after reading %s", e.Target, strings.Join(e.Relations, ", "))
}

// CopyState tracks non-persistable record reads, untrusted row fetches, and
// latched copy refusals across every connection and cursor of one host
// invocation.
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

// HasNonPersistable reports whether this invocation read a protected relation.
func (cs *CopyState) HasNonPersistable() bool {
	if cs == nil {
		return true
	}
	cs.mu.Lock()
	defer cs.mu.Unlock()
	return len(cs.nonPersistable) != 0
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
	refusal := *cs.refusal
	refusal.Relations = slices.Clone(refusal.Relations)
	return &refusal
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

// CheckWrite refuses to save a statement's result in target when it can hold
// text of a protected relation. That follows from sources, the protected
// relations that the statement itself reads. When the program supplied the
// statement or its values (computed), the host cannot see where they came from,
// so everything the invocation has read counts. The first refusal is latched:
// each session rolls back its own work, the one refused here at once and any
// other at its next commit.
func (cs *CopyState) CheckWrite(target string, sources []string, computed bool) error {
	if cs == nil {
		return nil
	}
	cs.mu.Lock()
	defer cs.mu.Unlock()
	read, reads := map[string]bool{}, 0
	if computed || cs.refusal != nil {
		maps.Copy(read, cs.nonPersistable)
	}
	for _, name := range sources {
		if rel, ok := recordrelations.Lookup(name); ok && !rel.Persistable {
			read[string(rel.Name)] = true
			reads++
		}
	}
	if cs.refusal == nil && len(read) == 0 {
		return nil
	}
	refusal := CopyRefusedError{Relations: slices.Sorted(maps.Keys(read)), Target: target, Unseen: reads == 0}
	if cs.refusal == nil {
		cs.refusal = &refusal
		return cs.latched()
	}
	return &refusal
}
