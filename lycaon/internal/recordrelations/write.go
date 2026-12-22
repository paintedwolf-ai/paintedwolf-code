package recordrelations

import (
	"slices"
	"strings"
)

// WriteForm names an admitted SQL write form for a writable record relation.
type WriteForm string

const (
	WriteFormInsert       WriteForm = "insert"
	WriteFormInsertSelect WriteForm = "insert_select"
	WriteFormUpdate       WriteForm = "update"
	WriteFormDelete       WriteForm = "delete"
)

// SettlementTiming declares when a committed request row is applied by its host
// service.
type SettlementTiming string

const (
	SettleCommit        SettlementTiming = "commit"
	SettleInvocationEnd SettlementTiming = "invocation_end"
)

// EffectClass declares the host service's effect class for approval and mode
// gating.
type EffectClass string

const (
	EffectHostState  EffectClass = "host_state"
	EffectWorkspace  EffectClass = "workspace"
	EffectEgress     EffectClass = "egress"
	EffectCredential EffectClass = "credential"
)

// WriteSpec declares how a writable record relation stages and validates host
// requests. It is designed to be populated directly from the relation catalog's
// generated write metadata.
type WriteSpec struct {
	Relation Name
	// Forms lists the admitted SQL write forms (insert, insert_select, update, delete).
	Forms []WriteForm
	// HostColumns are columns owned exclusively by the host. Naming any of them
	// in an INSERT or UPDATE (even with NULL) is refused with COMMAND_DATABASE_HOST_OWNED.
	HostColumns []string
	// ImmutableColumns are agent columns that cannot be modified by UPDATE.
	ImmutableColumns []string
	// UpdateColumns, when non-empty, restricts UPDATE to only these columns.
	UpdateColumns []string
	// PermanentRows refuses DELETE with rows_are_permanent (and UPDATE on
	// insert-only relations when ImmutableRows is false).
	PermanentRows bool
	// ImmutableRows refuses UPDATE of any agent column with check_immutable.
	ImmutableRows bool
	// IDColumn names the host-minted primary ID column (e.g. "id", "finding_id")
	// minted on INSERT when omitted.
	IDColumn string
	// ReferenceColumns maps folded column names on this relation to the target
	// writable relation whose host-minted ID they reference (e.g. "plan_id" ->
	// Plan). Staging carries this typed metadata so replay identity normalizes
	// only declared references to newly minted IDs, never literal scalars.
	ReferenceColumns map[string]Name
	// Defaults supplies host-provided default values for omitted columns on INSERT.
	Defaults map[string]any
	// Settles is "commit" (default when empty) or "invocation_end".
	Settles SettlementTiming
	// Effect is the host service's effect class.
	Effect EffectClass
	// Service names the host service function.
	Service string
	// ReadBackStagedOnly, when true, causes SELECT on this relation to return
	// only rows staged in the current transaction (e.g. result_acknowledgements).
	ReadBackStagedOnly bool
}

// IsRowidAlias reports whether col is one of SQLite's built-in rowid aliases.
func IsRowidAlias(col string) bool {
	switch asciiFold(col) {
	case "rowid", "oid", "_rowid_":
		return true
	default:
		return false
	}
}

// Canonicalize returns a defensive copy of spec with ASCII-folded identifiers
// and default settlement timing normalized.
func (s WriteSpec) Canonicalize() WriteSpec {
	settles := s.Settles
	if settles == "" {
		settles = SettleCommit
	}
	var defaults map[string]any
	if len(s.Defaults) > 0 {
		defaults = make(map[string]any, len(s.Defaults))
		for k, v := range s.Defaults {
			defaults[asciiFold(k)] = v
		}
	}
	var refCols map[string]Name
	if len(s.ReferenceColumns) > 0 {
		refCols = make(map[string]Name, len(s.ReferenceColumns))
		for k, v := range s.ReferenceColumns {
			refCols[asciiFold(k)] = Name(asciiFold(string(v)))
		}
	}
	return WriteSpec{
		Relation:           Name(asciiFold(string(s.Relation))),
		Forms:              slices.Clone(s.Forms),
		HostColumns:        foldSlice(s.HostColumns),
		ImmutableColumns:   foldSlice(s.ImmutableColumns),
		UpdateColumns:      foldSlice(s.UpdateColumns),
		PermanentRows:      s.PermanentRows,
		ImmutableRows:      s.ImmutableRows,
		IDColumn:           asciiFold(s.IDColumn),
		ReferenceColumns:   refCols,
		Defaults:           defaults,
		Settles:            settles,
		Effect:             s.Effect,
		Service:            s.Service,
		ReadBackStagedOnly: s.ReadBackStagedOnly,
	}
}

// AllowsForm reports whether form is admitted by this relation.
func (s WriteSpec) AllowsForm(form WriteForm) bool {
	return slices.Contains(s.Forms, form)
}

// IsHostColumn reports whether col is host-owned (including rowid aliases).
func (s WriteSpec) IsHostColumn(col string) bool {
	c := asciiFold(col)
	if IsRowidAlias(c) {
		return true
	}
	return slices.Contains(s.HostColumns, c)
}

// IsColumnImmutable reports whether col is explicitly immutable under UPDATE.
func (s WriteSpec) IsColumnImmutable(col string) bool {
	return slices.Contains(s.ImmutableColumns, asciiFold(col))
}

// AllowsUpdateColumn reports whether col may be updated when UPDATE is allowed.
func (s WriteSpec) AllowsUpdateColumn(col string) bool {
	c := asciiFold(col)
	if s.IsHostColumn(c) || s.ImmutableRows || s.IsColumnImmutable(c) {
		return false
	}
	if len(s.UpdateColumns) == 0 {
		return true
	}
	return slices.Contains(s.UpdateColumns, c)
}

func foldSlice(in []string) []string {
	if len(in) == 0 {
		return nil
	}
	out := make([]string, len(in))
	for i, s := range in {
		out[i] = asciiFold(s)
	}
	return out
}

func asciiFold(s string) string {
	return strings.ToLower(s)
}
