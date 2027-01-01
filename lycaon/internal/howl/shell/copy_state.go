package shell

import (
	"fmt"
	"maps"
	"math"
	"slices"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/lycaon/lycaon/internal/howl/internal/admit"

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

// HostRequest is one row that a statement writes to a record relation, as the
// saved-copy rule judges it.
type HostRequest struct {
	Table   string
	Columns []string
	Payload map[string]any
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

// writableColumn returns the write declaration of (table, column). A column that
// is not declared keeps whatever is written to it.
func writableColumn(table, column string) recordrelations.WriteColumnSpec {
	if rel, ok := recordrelations.Lookup(admit.Fold(table)); ok && rel.Write != nil {
		return rel.Write.Columns[admit.Fold(column)]
	}
	return recordrelations.WriteColumnSpec{}
}

func cloneScalarValue(v any) (any, bool) {
	switch x := v.(type) {
	case nil:
		return nil, true
	case string:
		if !utf8.ValidString(x) {
			return nil, false
		}
		return x, true
	case bool:
		return x, true
	case int:
		return int64(x), true
	case int8:
		return int64(x), true
	case int16:
		return int64(x), true
	case int32:
		return int64(x), true
	case int64:
		return x, true
	case uint:
		if uint64(x) > math.MaxInt64 {
			return nil, false
		}
		return int64(x), true
	case uint8:
		return int64(x), true
	case uint16:
		return int64(x), true
	case uint32:
		return int64(x), true
	case uint64:
		if x > math.MaxInt64 {
			return nil, false
		}
		return int64(x), true
	case float32:
		f := float64(x)
		if math.IsNaN(f) || math.IsInf(f, 0) {
			return nil, false
		}
		return f, true
	case float64:
		if math.IsNaN(x) || math.IsInf(x, 0) {
			return nil, false
		}
		return x, true
	case []byte:
		if x == nil {
			return nil, true
		}
		cp := make([]byte, len(x))
		copy(cp, x)
		return cp, true
	default:
		return nil, false
	}
}

// freezeHostRequest validates 1-to-1 key identity between req.Columns and
// req.Payload under the shared SQLite ASCII fold, rejects malformed UTF-8 in
// identifiers and text values, constrains every payload value to the supported
// SQLite scalar domain (with non-nil owned []byte copies distinct from NULL,
// and typed nil []byte normalized to NULL), rejects duplicate folded keys or
// unvalidated payload entries, and returns an immutable copy.
func freezeHostRequest(req HostRequest) (HostRequest, bool) {
	if req.Table == "" || !utf8.ValidString(req.Table) || len(req.Columns) == 0 || len(req.Payload) != len(req.Columns) {
		return HostRequest{}, false
	}
	foldedCols := make([]string, 0, len(req.Columns))
	seenCols := make(map[string]bool, len(req.Columns))
	for _, col := range req.Columns {
		if col == "" || !utf8.ValidString(col) {
			return HostRequest{}, false
		}
		fc := admit.Fold(col)
		if seenCols[fc] {
			return HostRequest{}, false
		}
		seenCols[fc] = true
		foldedCols = append(foldedCols, fc)
	}
	frozenPayload := make(map[string]any, len(req.Payload))
	for k, v := range req.Payload {
		if !utf8.ValidString(k) {
			return HostRequest{}, false
		}
		fk := admit.Fold(k)
		if !seenCols[fk] {
			return HostRequest{}, false
		}
		if _, dup := frozenPayload[fk]; dup {
			return HostRequest{}, false
		}
		cloned, ok := cloneScalarValue(v)
		if !ok {
			return HostRequest{}, false
		}
		frozenPayload[fk] = cloned
	}
	if len(frozenPayload) != len(foldedCols) {
		return HostRequest{}, false
	}
	return HostRequest{
		Table:   admit.Fold(req.Table),
		Columns: foldedCols,
		Payload: frozenPayload,
	}, true
}

func isContentFreeFrozenRequest(frozen HostRequest) bool {
	return !slices.ContainsFunc(frozen.Columns, func(col string) bool {
		return !writableColumn(frozen.Table, col).ContentFree(frozen.Payload[col])
	})
}

func (cs *CopyState) checkFrozenHostRequest(frozen HostRequest, extraNonPersistable []string) error {
	if cs == nil {
		return nil
	}
	if isContentFreeFrozenRequest(frozen) {
		if ref, ok := cs.Refused(); ok {
			return ref
		}
		return nil
	}
	if cs.staysWithOwner(frozen.Table, extraNonPersistable) {
		return nil
	}
	return cs.CheckWrite(frozen.Table, extraNonPersistable)
}

// staysWithOwner reports whether relation holds the session's own rows and every
// protected row read so far is one the same owner keeps for that session. What
// is written then stays where it is kept.
func (cs *CopyState) staysWithOwner(relation string, sources []string) bool {
	target, ok := recordrelations.Lookup(relation)
	if !ok || target.Write == nil || !target.Write.OwnRows {
		return false
	}
	leaves := func(name string) bool {
		source, ok := recordrelations.Lookup(admit.Fold(name))
		return !ok || source.Write == nil || !source.Write.OwnRows || source.Owner != target.Owner
	}
	cs.mu.Lock()
	defer cs.mu.Unlock()
	for name := range cs.nonPersistable {
		if leaves(name) {
			return false
		}
	}
	return cs.refusal == nil && !slices.ContainsFunc(sources, leaves)
}

// CheckHostRequest enforces the saved-copy rule for a write to a host relation.
// A write whose every value is content-free under the relation's declaration is
// permitted after a protected read unless a refusal has already latched. Any
// other is refused and discards all uncommitted work.
func (cs *CopyState) CheckHostRequest(req HostRequest, extraNonPersistable []string) error {
	if cs == nil {
		return nil
	}
	frozen, ok := freezeHostRequest(req)
	if !ok {
		return cs.CheckWrite(admit.Fold(req.Table), extraNonPersistable)
	}
	return cs.checkFrozenHostRequest(frozen, extraNonPersistable)
}

// checkRequest refuses to write what must not be saved into a column that
// keeps it.
func (cs *CopyState) checkRequest(p *admit.Plan, sources []string) error {
	if !cs.HasNonPersistable() && len(sources) == 0 {
		return nil
	}
	if ref, ok := cs.Refused(); ok {
		return classify(RecordsCopyRefused, ref)
	}
	for o, cols := range p.RequestWriteCols {
		for col := range cols {
			if !writableColumn(o.Name, col).KeepsText() || cs.staysWithOwner(o.Name, sources) {
				continue
			}
			if err := cs.CheckWrite(o.Name, sources); err != nil {
				return classify(RecordsCopyRefused, err)
			}
		}
	}
	return nil
}
