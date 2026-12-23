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

// HostRequest represents a staged host-owned request (such as a plan edit,
// acknowledgement, or shared finding) inside an open transaction. Requests
// persist in main.howl_outbox in the committing SQLite transaction with a
// stable deterministic ID and are discarded on rollback or refusal.
type HostRequest struct {
	ID      string
	Table   string
	Columns []string
	Payload map[string]any
}

// CopyState tracks non-persistable record reads, untrusted row fetches, and
// latched copy refusals across every connection, prepared statement, and
// cursor of one host invocation. Request staging and settlement belong to each
// connection's transaction and savepoints.
type CopyState struct {
	mu             sync.Mutex
	nonPersistable map[string]bool
	refused        bool
	refusal        *CopyRefusedError
	untrusted      bool
	nextDiscardID  int
	discards       map[int]func()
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

// CopyColumnDomain classifies whether a writable host column can carry
// arbitrary copyable text or is restricted to a host-validated closed domain.
// Unknown tables and unknown columns always default to CopyDomainProtected.
type CopyColumnDomain int

const (
	CopyDomainProtected CopyColumnDomain = iota
	CopyDomainClosedEnum
	CopyDomainInteger
	CopyDomainMintedID
)

// WritableColumnSpec is the single authoritative contract for each writable
// host-request column's copy-protection domain and value rules.
type WritableColumnSpec struct {
	Table   string
	Column  string
	Domain  CopyColumnDomain
	Allowed []string
}

var writableColumnRegistry = []WritableColumnSpec{
	// result_acknowledgements
	{Table: "result_acknowledgements", Column: "task_id", Domain: CopyDomainMintedID},
	// plan
	{Table: "plan", Column: "plan_id", Domain: CopyDomainMintedID},
	{Table: "plan", Column: "position", Domain: CopyDomainInteger},
	{Table: "plan", Column: "state", Domain: CopyDomainClosedEnum, Allowed: []string{"pending", "in_progress", "done", "skipped", "blocked"}},
	{Table: "plan", Column: "label", Domain: CopyDomainProtected},
	// plan_checks
	{Table: "plan_checks", Column: "plan_id", Domain: CopyDomainMintedID},
	{Table: "plan_checks", Column: "position", Domain: CopyDomainInteger},
	{Table: "plan_checks", Column: "state", Domain: CopyDomainClosedEnum, Allowed: []string{"pending", "passed", "failed", "skipped"}},
	{Table: "plan_checks", Column: "kind", Domain: CopyDomainClosedEnum, Allowed: []string{"command", "test", "build", "lint", "artifact"}},
	{Table: "plan_checks", Column: "artifact_kind", Domain: CopyDomainClosedEnum, Allowed: []string{"file", "diff", "plan", "receipt"}},
	{Table: "plan_checks", Column: "minimum", Domain: CopyDomainInteger},
	{Table: "plan_checks", Column: "maximum", Domain: CopyDomainInteger},
	{Table: "plan_checks", Column: "selector", Domain: CopyDomainProtected},
	// shared_findings (all content-bearing fields are protected)
	{Table: "shared_findings", Column: "summary", Domain: CopyDomainProtected},
	{Table: "shared_findings", Column: "body", Domain: CopyDomainProtected},
	{Table: "shared_findings", Column: "ref", Domain: CopyDomainProtected},
}

var hostOwnedColumnRegistry = map[string]map[string]bool{
	"plan": {
		"id": true,
	},
	"plan_checks": {
		"id":              true,
		"superseded_by":   true,
		"decision":        true,
		"reason":          true,
		"receipt_id":      true,
		"subject_kind":    true,
		"same_generation": true,
	},
	"shared_findings": {
		"finding_id": true,
		"seq":        true,
		"worker_id":  true,
		"created_at": true,
	},
}

// FoldIdentifier applies SQLite's ASCII case-folding to an identifier.
func FoldIdentifier(s string) string {
	return admit.Fold(s)
}

// IsHostOwnedColumn reports whether (table, column) is a host-owned column
// that agent statements may never specify.
func IsHostOwnedColumn(table, column string) bool {
	cols := hostOwnedColumnRegistry[admit.Fold(table)]
	return cols != nil && cols[admit.Fold(column)]
}

// IsKnownWritableColumn reports whether (table, column) is declared in the
// authoritative writable column contract.
func IsKnownWritableColumn(table, column string) bool {
	t := admit.Fold(table)
	c := admit.Fold(column)
	for _, s := range writableColumnRegistry {
		if s.Table == t && s.Column == c {
			return true
		}
	}
	return false
}

// LookupWritableColumn returns the authoritative copy-protection contract for
// (table, column) using the shared SQLite ASCII fold. Unknown tables or
// columns default to CopyDomainProtected. The returned Allowed slice is a
// defensive copy.
func LookupWritableColumn(table, column string) WritableColumnSpec {
	t := admit.Fold(table)
	c := admit.Fold(column)
	for _, s := range writableColumnRegistry {
		if s.Table == t && s.Column == c {
			s.Allowed = slices.Clone(s.Allowed)
			return s
		}
	}
	return WritableColumnSpec{Table: t, Column: c, Domain: CopyDomainProtected}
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
		ID:      req.ID,
		Table:   admit.Fold(req.Table),
		Columns: foldedCols,
		Payload: frozenPayload,
	}, true
}

func cloneHostRequests(reqs []HostRequest) []HostRequest {
	if len(reqs) == 0 {
		return nil
	}
	out := make([]HostRequest, len(reqs))
	for i, r := range reqs {
		cp := HostRequest{
			ID:      r.ID,
			Table:   r.Table,
			Columns: slices.Clone(r.Columns),
			Payload: make(map[string]any, len(r.Payload)),
		}
		for k, v := range r.Payload {
			if cloned, ok := cloneScalarValue(v); ok {
				cp.Payload[k] = cloned
			}
		}
		out[i] = cp
	}
	return out
}

func validContentFreeValue(spec WritableColumnSpec, val any, isMintedID func(table, column, id string) bool) bool {
	switch spec.Domain {
	case CopyDomainClosedEnum:
		s, ok := val.(string)
		return ok && slices.Contains(spec.Allowed, s)
	case CopyDomainInteger:
		_, ok := val.(int64)
		return ok
	case CopyDomainMintedID:
		id, ok := val.(string)
		if !ok || id == "" || isMintedID == nil {
			return false
		}
		return isMintedID(spec.Table, spec.Column, id)
	default:
		return false
	}
}

func isContentFreeFrozenRequest(frozen HostRequest, isMintedID func(table, column, id string) bool) bool {
	for _, col := range frozen.Columns {
		spec := LookupWritableColumn(frozen.Table, col)
		if spec.Domain == CopyDomainProtected {
			return false
		}
		if !validContentFreeValue(spec, frozen.Payload[col], isMintedID) {
			return false
		}
	}
	return true
}

func (cs *CopyState) checkFrozenHostRequest(frozen HostRequest, isMintedID func(table, column, id string) bool, extraNonPersistable []string) error {
	if cs == nil {
		return nil
	}
	if isContentFreeFrozenRequest(frozen, isMintedID) {
		if ref, ok := cs.Refused(); ok {
			return ref
		}
		return nil
	}
	return cs.CheckWrite(frozen.Table, extraNonPersistable)
}

// CheckHostRequest enforces the saved-copy rule for a host request write
// using the authoritative WritableColumnSpecs contract and value/ID
// validation. Content-free writes whose values validate are permitted after a
// protected read unless a refusal has already latched; protected, unknown, or
// invalid writes are refused and discard all uncommitted work.
func (cs *CopyState) CheckHostRequest(req HostRequest, isMintedID func(table, column, id string) bool, extraNonPersistable []string) error {
	if cs == nil {
		return nil
	}
	frozen, ok := freezeHostRequest(req)
	if !ok {
		return cs.CheckWrite(admit.Fold(req.Table), extraNonPersistable)
	}
	return cs.checkFrozenHostRequest(frozen, isMintedID, extraNonPersistable)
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
			if LookupWritableColumn(o.Name, col).Domain != CopyDomainProtected {
				continue
			}
			if err := cs.CheckWrite(o.Name, sources); err != nil {
				return classify(RecordsCopyRefused, err)
			}
		}
	}
	return nil
}
