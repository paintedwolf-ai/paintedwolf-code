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

// HostRequest represents a staged host-owned request (such as a plan edit,
// acknowledgement, or shared finding) inside an open transaction. Requests
// apply only when their transaction commits and are discarded on refusal.
type HostRequest struct {
	Table   string
	Columns []string
	Payload map[string]any
}

// CopyState tracks non-persistable record reads, untrusted row fetches,
// uncommitted host requests, and latched copy refusals across every
// connection, prepared statement, and cursor of one host invocation.
type CopyState struct {
	mu                sync.Mutex
	nonPersistable    map[string]bool
	refused           bool
	refusal           *CopyRefusedError
	untrusted         bool
	stagedRequests    []HostRequest
	committedRequests []HostRequest
	nextDiscardID     int
	discards          map[int]func()
}

// NewCopyState creates one host-invocation copy state shared across all
// connections and statements of that invocation.
func NewCopyState() *CopyState {
	return &CopyState{
		nonPersistable: map[string]bool{},
		discards:       map[int]func(){},
	}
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

// RelationsRead returns the sorted non-persistable record relations read so
// far in this invocation.
func (cs *CopyState) RelationsRead() []string {
	if cs == nil {
		return nil
	}
	cs.mu.Lock()
	defer cs.mu.Unlock()
	if len(cs.nonPersistable) == 0 {
		return nil
	}
	out := slices.Collect(maps.Keys(cs.nonPersistable))
	slices.Sort(out)
	return out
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
	if !cs.refused || cs.refusal == nil {
		return nil, false
	}
	cp := &CopyRefusedError{
		Relations: slices.Clone(cs.refusal.Relations),
		Target:    cs.refusal.Target,
	}
	return cp, true
}

// RegisterDiscard registers a callback invoked whenever a copy refusal
// discards uncommitted work across the invocation. The returned function
// unregisters the callback.
func (cs *CopyState) RegisterDiscard(fn func()) func() {
	if cs == nil || fn == nil {
		return func() {}
	}
	cs.mu.Lock()
	cs.nextDiscardID++
	id := cs.nextDiscardID
	cs.discards[id] = fn
	cs.mu.Unlock()
	return func() {
		cs.mu.Lock()
		delete(cs.discards, id)
		cs.mu.Unlock()
	}
}

// CheckWrite enforces the saved-copy rule for a persistent write target before
// stepping. If the invocation has read (or this statement reads) any
// non-persistable relation, or if a prior refusal already latched, it latches
// refusal, discards all uncommitted requests and registered staged changes,
// and returns a typed *CopyRefusedError.
func (cs *CopyState) CheckWrite(target string, extraNonPersistable []string) error {
	if cs == nil {
		return nil
	}
	cs.mu.Lock()
	for _, name := range extraNonPersistable {
		if rel, ok := recordrelations.Lookup(name); ok && !rel.Persistable {
			cs.nonPersistable[string(rel.Name)] = true
		}
	}
	if !cs.refused && len(cs.nonPersistable) == 0 {
		cs.mu.Unlock()
		return nil
	}
	rels := slices.Collect(maps.Keys(cs.nonPersistable))
	slices.Sort(rels)
	cs.refused = true
	err := &CopyRefusedError{Relations: rels, Target: target}
	if cs.refusal == nil {
		cs.refusal = &CopyRefusedError{Relations: slices.Clone(rels), Target: target}
	}
	cs.stagedRequests = nil
	callbacks := make([]func(), 0, len(cs.discards))
	for _, fn := range cs.discards {
		callbacks = append(callbacks, fn)
	}
	cs.mu.Unlock()
	for _, fn := range callbacks {
		fn()
	}
	return err
}

var (
	contentFreePlanCols = map[string]bool{
		"state":    true,
		"position": true,
		"plan_id":  true,
	}
	contentFreePlanCheckCols = map[string]bool{
		"state":         true,
		"position":      true,
		"plan_id":       true,
		"kind":          true,
		"artifact_kind": true,
		"minimum":       true,
		"maximum":       true,
	}
)

// IsContentFreeHostWrite reports whether writing only columns of table carries
// no copyable content: result_acknowledgements.task_id and the closed-value,
// integer, and ID columns of plan and plan_checks. All text columns (such as
// plan.label, plan_checks text predicates, and shared_findings summary/body/ref)
// and all root tables are persistent copies.
func IsContentFreeHostWrite(table string, columns []string) bool {
	if len(columns) == 0 {
		return false
	}
	switch strings.ToLower(table) {
	case "result_acknowledgements":
		for _, c := range columns {
			if strings.ToLower(c) != "task_id" {
				return false
			}
		}
		return true
	case "plan":
		for _, c := range columns {
			if !contentFreePlanCols[strings.ToLower(c)] {
				return false
			}
		}
		return true
	case "plan_checks":
		for _, c := range columns {
			if !contentFreePlanCheckCols[strings.ToLower(c)] {
				return false
			}
		}
		return true
	default:
		return false
	}
}

// CheckHostRequest enforces the saved-copy rule for a host request write
// (plan, plan_checks, result_acknowledgements, shared_findings). Content-free
// writes are permitted after a protected read unless a refusal has already
// latched; content-carrying writes (including shared_findings.summary, body,
// or ref) are refused and discard all uncommitted work.
func (cs *CopyState) CheckHostRequest(table string, columns []string, extraNonPersistable []string) error {
	if cs == nil {
		return nil
	}
	if IsContentFreeHostWrite(table, columns) {
		if ref, ok := cs.Refused(); ok {
			return ref
		}
		return nil
	}
	return cs.CheckWrite(table, extraNonPersistable)
}

// StageRequest validates and stages a host request in the open transaction.
func (cs *CopyState) StageRequest(req HostRequest) error {
	if cs == nil {
		return nil
	}
	if err := cs.CheckHostRequest(req.Table, req.Columns, nil); err != nil {
		return err
	}
	cs.mu.Lock()
	defer cs.mu.Unlock()
	if cs.refused {
		return &CopyRefusedError{
			Relations: slices.Clone(cs.refusal.Relations),
			Target:    req.Table,
		}
	}
	cs.stagedRequests = append(cs.stagedRequests, req)
	return nil
}

// CommitRequests applies all currently staged host requests as committed. If a
// copy refusal has latched, nothing commits and the refusal is returned.
func (cs *CopyState) CommitRequests() error {
	if cs == nil {
		return nil
	}
	cs.mu.Lock()
	defer cs.mu.Unlock()
	if cs.refused {
		cs.stagedRequests = nil
		return &CopyRefusedError{
			Relations: slices.Clone(cs.refusal.Relations),
			Target:    cs.refusal.Target,
		}
	}
	if len(cs.stagedRequests) > 0 {
		cs.committedRequests = append(cs.committedRequests, cs.stagedRequests...)
		cs.stagedRequests = nil
	}
	return nil
}

// DiscardStagedRequests drops uncommitted host requests (e.g. on ROLLBACK).
func (cs *CopyState) DiscardStagedRequests() {
	if cs == nil {
		return
	}
	cs.mu.Lock()
	cs.stagedRequests = nil
	cs.mu.Unlock()
}

// CommittedRequests returns a copy of all host requests committed before any
// refusal.
func (cs *CopyState) CommittedRequests() []HostRequest {
	if cs == nil {
		return nil
	}
	cs.mu.Lock()
	defer cs.mu.Unlock()
	return slices.Clone(cs.committedRequests)
}

// StagedRequests returns a copy of uncommitted staged host requests.
func (cs *CopyState) StagedRequests() []HostRequest {
	if cs == nil {
		return nil
	}
	cs.mu.Lock()
	defer cs.mu.Unlock()
	return slices.Clone(cs.stagedRequests)
}
