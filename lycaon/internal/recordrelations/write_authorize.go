package recordrelations

import (
	"fmt"
	"slices"
	"strings"
)

// WriteContext identifies the execution context attempting a records write.
type WriteContext string

const (
	WriteContextForegroundSQLite WriteContext = "foreground_sqlite3"
	WriteContextForegroundPython WriteContext = "foreground_python"
	WriteContextBackgroundJob    WriteContext = "background_job"
	WriteContextSavedView        WriteContext = "saved_view"
	WriteContextWait             WriteContext = "wait"
	WriteContextSubscribe        WriteContext = "subscribe"
	WriteContextTrigger          WriteContext = "trigger"
)

// allWriteContexts lists every execution context in the authority matrix.
var allWriteContexts = []WriteContext{
	WriteContextForegroundSQLite,
	WriteContextForegroundPython,
	WriteContextBackgroundJob,
	WriteContextSavedView,
	WriteContextWait,
	WriteContextSubscribe,
	WriteContextTrigger,
}

// WriteContexts returns a copy of every execution context in the matrix.
func WriteContexts() []WriteContext {
	return slices.Clone(allWriteContexts)
}

// AdmitsWrite reports whether ctx is an interactive foreground context that may
// stage record writes.
func (c WriteContext) AdmitsWrite() bool {
	return c == WriteContextForegroundSQLite || c == WriteContextForegroundPython
}

// WriteMode captures the session approval/read-only mode for a statement.
type WriteMode string

const (
	WriteModeNormal   WriteMode = "normal"
	WriteModeAsk      WriteMode = "ask"
	WriteModeReadOnly WriteMode = "read_only"
)

// allWriteModes lists every session mode in the authority matrix.
var allWriteModes = []WriteMode{
	WriteModeNormal,
	WriteModeAsk,
	WriteModeReadOnly,
}

// WriteModes returns a copy of every session mode in the authority matrix.
func WriteModes() []WriteMode {
	return slices.Clone(allWriteModes)
}

// ValidWriteMode reports whether m is one of the closed session write modes.
func ValidWriteMode(m WriteMode) bool {
	return slices.Contains(allWriteModes, m)
}

// WriteRefusalReason is the closed typed reason why a write statement was refused.
type WriteRefusalReason string

const (
	ReasonReadOnlyRelation         WriteRefusalReason = "read_only_relation"
	ReasonWithheldKind             WriteRefusalReason = "withheld_kind"
	ReasonRoleDenied               WriteRefusalReason = "role_denied"
	ReasonOperationDenied          WriteRefusalReason = "operation_denied"
	ReasonUnknownOperation         WriteRefusalReason = "unknown_operation"
	ReasonOperationAmbiguous       WriteRefusalReason = "operation_ambiguous"
	ReasonConflictClauseNotAllowed WriteRefusalReason = "conflict_clause_not_allowed"
	ReasonContextNotAllowed        WriteRefusalReason = "write_context_not_allowed"
	ReasonReadOnlyMode             WriteRefusalReason = "read_only"
	ReasonFormNotAllowed           WriteRefusalReason = "form_not_allowed"
	ReasonHostOwnedColumn          WriteRefusalReason = "host_owned_column"
	ReasonNotOwnWorker             WriteRefusalReason = "not_own_worker"
	ReasonColumnNotAllowed         WriteRefusalReason = "column_not_allowed"
)

// WriteError is a typed refusal from write authorization.
type WriteError struct {
	Code        string
	Reason      WriteRefusalReason
	Relation    Name
	OperationID string
	Column      string
	Form        WriteFormKind
	Context     WriteContext
}

func (e *WriteError) Error() string {
	if e.Code != "" && e.Column != "" {
		return fmt.Sprintf("%s: column %s on %s is host-owned", e.Code, e.Column, e.Relation)
	}
	if e.Column != "" {
		return fmt.Sprintf("write to %s.%s refused: %s", e.Relation, e.Column, e.Reason)
	}
	if e.OperationID != "" {
		return fmt.Sprintf("write operation %s on %s refused: %s", e.OperationID, e.Relation, e.Reason)
	}
	return fmt.Sprintf("write to %s refused: %s", e.Relation, e.Reason)
}

// WriteRequest describes one candidate write statement for authorization.
// Policy state (withheld kinds, denied kinds, operation restrictions, topology)
// lives on Reach; the request carries only statement and host-envelope facts.
type WriteRequest struct {
	Form              WriteFormKind
	Columns           []string
	Values            map[string]any
	Before            map[string]any
	TargetRow         map[string]any
	Context           WriteContext
	Mode              WriteMode
	ReadOnly          bool
	HasConflictClause bool
}

// BoundWriteRow is one typed SQL-bound row supplied by the staging adapter
// after SQLite parameter binding and expression evaluation, so operation
// resolution, ownership, and immutable-column checks run on actual bound values
// before any effect executes.
type BoundWriteRow struct {
	Form              WriteFormKind
	Columns           []string
	Values            map[string]any
	Before            map[string]any
	TargetRow         map[string]any
	Context           WriteContext
	Mode              WriteMode
	ReadOnly          bool
	HasConflictClause bool
}

// AuthorizeBoundRow resolves the typed WriteOperation from row's bound values
// and enforces host context, read-only authority, ownership, and immutable
// field constraints before any effect executes.
func (r Reach) AuthorizeBoundRow(rel Relation, row BoundWriteRow) WriteDecision {
	return r.AuthorizeWrite(rel, WriteRequest{
		Form:              row.Form,
		Columns:           row.Columns,
		Values:            row.Values,
		Before:            row.Before,
		TargetRow:         row.TargetRow,
		Context:           row.Context,
		Mode:              row.Mode,
		ReadOnly:          row.ReadOnly,
		HasConflictClause: row.HasConflictClause,
	})
}

// AuthorizeBoundStatement authorizes every typed bound row produced by a single
// SQL statement (including statements with bound parameters or differing
// discriminators across rows). If any row is refused, the entire statement is
// refused atomically with zero admitted decisions.
func (r Reach) AuthorizeBoundStatement(rel Relation, rows []BoundWriteRow) ([]WriteDecision, error) {
	if len(rows) == 0 {
		return nil, nil
	}
	decisions := make([]WriteDecision, 0, len(rows))
	for _, row := range rows {
		dec := r.AuthorizeBoundRow(rel, row)
		if !dec.Allowed {
			return nil, dec.Refusal
		}
		decisions = append(decisions, dec)
	}
	return decisions, nil
}

// WriteDecision is the typed outcome of authorizing a write against Reach and
// the relation's WriteSpec.
type WriteDecision struct {
	Allowed     bool
	OperationID string
	Operation   WriteOperation
	OwnerRole   WriteOwnerScope
	Settles     SettlePoint
	Service     string
	Effect      EffectClass
	Refusal     *WriteError
}

// ResolveOperation selects the single typed WriteOperation matching form,
// changed columns, and (when declared) the closed typed discriminator in values.
// Unknown or ambiguous input is rejected before staging.
func (w *WriteSpec) ResolveOperation(
	form WriteFormKind,
	cols []string,
	values map[string]any,
) (WriteOperation, WriteRefusalReason, bool) {
	if w == nil || len(w.Operations) == 0 {
		return WriteOperation{}, ReasonReadOnlyRelation, false
	}
	var formMatched []WriteOperation
	for _, op := range w.Operations {
		if writeFormAdmitted(op.Forms, form, cols) {
			formMatched = append(formMatched, op)
		}
	}
	if len(formMatched) == 0 {
		return WriteOperation{}, ReasonFormNotAllowed, false
	}

	var matched []WriteOperation
	sawDiscriminator := false
	for _, op := range formMatched {
		if op.Discriminator == nil {
			matched = append(matched, op)
			continue
		}
		sawDiscriminator = true
		raw, ok := values[op.Discriminator.Column]
		if !ok {
			// Check defaults if omitted on insert.
			if def, hasDef := op.Defaults[op.Discriminator.Column]; hasDef {
				raw = def
				ok = true
			}
		}
		if !ok {
			continue
		}
		val, isStr := raw.(string)
		if !isStr {
			continue
		}
		if slices.Contains(op.Discriminator.Values, val) {
			matched = append(matched, op)
		}
	}
	if len(matched) == 0 {
		if sawDiscriminator {
			return WriteOperation{}, ReasonUnknownOperation, false
		}
		return WriteOperation{}, ReasonFormNotAllowed, false
	}
	if len(matched) > 1 {
		return WriteOperation{}, ReasonOperationAmbiguous, false
	}
	return matched[0], "", true
}

// AuthorizeWrite decides whether this actor may execute req on rel using only
// the actor's pinned Reach, Topology and rel.Write.
func (r Reach) AuthorizeWrite(rel Relation, req WriteRequest) WriteDecision {
	refuse := func(reason WriteRefusalReason, code, opID, col string) WriteDecision {
		return WriteDecision{
			Allowed: false,
			Refusal: &WriteError{
				Code:        code,
				Reason:      reason,
				Relation:    rel.Name,
				OperationID: opID,
				Column:      col,
				Form:        req.Form,
				Context:     req.Context,
			},
		}
	}
	if !req.Context.AdmitsWrite() {
		return refuse(ReasonContextNotAllowed, "", "", "")
	}
	if req.ReadOnly || !ValidWriteMode(req.Mode) || req.Mode == WriteModeAsk || req.Mode == WriteModeReadOnly {
		return refuse(ReasonReadOnlyMode, "", "", "")
	}
	if rel.Write == nil {
		return refuse(ReasonReadOnlyRelation, "", "", "")
	}
	if req.HasConflictClause {
		return refuse(ReasonConflictClauseNotAllowed, "", "", "")
	}
	if col, isHost := firstRelationHostColumn(rel.Write, req.Columns); isHost {
		return refuse(ReasonHostOwnedColumn, CodeHostOwned, "", col)
	}
	op, resolveReason, ok := rel.Write.ResolveOperation(req.Form, req.Columns, req.Values)
	if !ok {
		return refuse(resolveReason, "", "", "")
	}
	if r.DeniedKinds[rel.Kind] {
		// Under Decision 276, a coordination deny rule bars new rounds while
		// preserving authorized in-flight worker writes for running rounds.
		if !(rel.Kind == CoordinationKind && r.Topology.IsWorker && !op.OpensNewRound) {
			return refuse(ReasonRoleDenied, "", op.ID, "")
		}
	}
	if !r.AllowedWriteKind(rel.Kind) {
		return refuse(ReasonWithheldKind, "", op.ID, "")
	}
	if !r.AllowedWriteOperation(rel.Kind, op.ID) {
		return refuse(ReasonOperationDenied, "", op.ID, "")
	}
	ownerRule, ok := r.matchWriteOwner(op.Owner, req.TargetRow)
	if !ok {
		return refuse(ReasonNotOwnWorker, "", op.ID, "")
	}
	if col, isHost := firstOwnerHostColumn(ownerRule, req.Columns); isHost {
		return refuse(ReasonHostOwnedColumn, CodeHostOwned, op.ID, col)
	}
	for _, col := range req.Columns {
		if slices.Contains(ownerRule.ForbiddenColumns, col) {
			return refuse(ReasonColumnNotAllowed, "", op.ID, col)
		}
		if req.Form == WriteFormUpdate && (op.ImmutableRows || slices.Contains(op.ImmutableColumns, col)) {
			return refuse(ReasonColumnNotAllowed, "", op.ID, col)
		}
		if _, known := rel.Write.Columns[col]; !known {
			return refuse(ReasonColumnNotAllowed, "", op.ID, col)
		}
	}
	if req.Form == WriteFormDelete && op.PermanentRows {
		return refuse(ReasonFormNotAllowed, "", op.ID, "")
	}
	if req.Form == WriteFormUpdate && req.Before != nil {
		for _, col := range op.ImmutableColumns {
			beforeVal, hasBefore := req.Before[col]
			afterVal, hasAfter := req.Values[col]
			if hasBefore && hasAfter && fmt.Sprint(beforeVal) != fmt.Sprint(afterVal) {
				return refuse(ReasonColumnNotAllowed, "", op.ID, col)
			}
		}
	}
	if req.Form == WriteFormInsert || req.Form == WriteFormInsertSelect {
		for _, reqCol := range ownerRule.RequiredColumns {
			if !slices.Contains(req.Columns, reqCol) {
				return refuse(ReasonColumnNotAllowed, "", op.ID, reqCol)
			}
		}
	}
	if !r.Topology.ownsWriteTarget(ownerRule.Role, req.Form, req.TargetRow) {
		return refuse(ReasonNotOwnWorker, "", op.ID, "")
	}
	return WriteDecision{
		Allowed:     true,
		OperationID: op.ID,
		Operation:   op,
		OwnerRole:   ownerRule.Role,
		Settles:     op.Settles,
		Service:     op.Service,
		Effect:      op.Effect,
	}
}

// matchWriteOwner selects the owner rule for r.Topology and targetRow,
// distinguishing coordinator session ownership from ownership of a worker.
func (r Reach) matchWriteOwner(rules []WriteOwnerRule, targetRow map[string]any) (WriteOwnerRule, bool) {
	top := r.Topology
	_, hasWID, _ := extractBoundID(targetRow, "worker_id")
	_, hasLID, _ := extractBoundID(targetRow, "leg_id")
	var fallback *WriteOwnerRule
	for i := range rules {
		rule := rules[i]
		switch rule.Role {
		case OwnerWorkerLeg:
			if top.IsWorker && top.WorkerID != "" && top.LegID != "" && top.SessionID != "" {
				return rule, true
			}
		case OwnerCoordinatorWorkers:
			if !top.IsWorker && top.SessionID != "" {
				if hasWID {
					return rule, true
				}
				if fallback == nil {
					cp := rule
					fallback = &cp
				}
			}
		case OwnerCoordinatorSession:
			if !top.IsWorker && top.SessionID != "" {
				if !hasWID && !hasLID {
					return rule, true
				}
				if fallback == nil {
					cp := rule
					fallback = &cp
				}
			}
		case OwnerSelfSession:
			if top.SessionID != "" {
				return rule, true
			}
		}
	}
	if fallback != nil {
		return *fallback, true
	}
	return WriteOwnerRule{}, false
}

func writeFormAdmitted(forms []WriteFormSpec, form WriteFormKind, cols []string) bool {
	for _, spec := range forms {
		if spec.Kind != form {
			continue
		}
		if form != WriteFormUpdate {
			return true
		}
		if len(cols) == 0 {
			return false
		}
		allAllowed := true
		for _, col := range cols {
			if !slices.Contains(spec.Columns, col) {
				allAllowed = false
				break
			}
		}
		if allAllowed {
			return true
		}
	}
	return false
}

func firstRelationHostColumn(w *WriteSpec, cols []string) (string, bool) {
	for _, col := range cols {
		if w.IsHostColumn(col) {
			return col, true
		}
	}
	return "", false
}

func firstOwnerHostColumn(owner WriteOwnerRule, cols []string) (string, bool) {
	for _, col := range cols {
		if slices.Contains(owner.HostColumns, col) {
			return col, true
		}
	}
	return "", false
}

// extractBoundID reads a string identity key from row. Missing keys report
// present=false, ok=true; nil, empty or non-string values report present=true,
// ok=false so malformed keys are never silently treated as unconstrained.
func extractBoundID(row map[string]any, key string) (val string, present bool, ok bool) {
	if row == nil {
		return "", false, true
	}
	raw, exists := row[key]
	if !exists {
		return "", false, true
	}
	s, isStr := raw.(string)
	if !isStr || strings.TrimSpace(s) == "" {
		return "", true, false
	}
	return s, true, true
}

// ownsWriteTarget separates host binding of new rows (INSERT / INSERT ... SELECT)
// from proof of existing row ownership (UPDATE / DELETE). Existing row mutations
// require the actual bound relation key and principal pair; malformed, partial
// or swapped keys always fail closed. Runner/sandbox identity is never consulted.
func (top Topology) ownsWriteTarget(role WriteOwnerScope, form WriteFormKind, targetRow map[string]any) bool {
	sid, hasSID, okSID := extractBoundID(targetRow, "session_id")
	wid, hasWID, okWID := extractBoundID(targetRow, "worker_id")
	lid, hasLID, okLID := extractBoundID(targetRow, "leg_id")
	if !okSID || !okWID || !okLID {
		return false
	}

	isMutation := form == WriteFormUpdate || form == WriteFormDelete
	if isMutation && len(targetRow) == 0 {
		return false
	}

	switch role {
	case OwnerWorkerLeg:
		if !top.IsWorker || top.SessionID == "" || top.WorkerID == "" || top.LegID == "" {
			return false
		}
		if isMutation {
			return hasSID && hasWID && hasLID &&
				sid == top.SessionID && wid == top.WorkerID && lid == top.LegID
		}
		if hasSID && sid != top.SessionID {
			return false
		}
		if hasWID && wid != top.WorkerID {
			return false
		}
		if hasLID && lid != top.LegID {
			return false
		}
		return true

	case OwnerCoordinatorWorkers:
		if top.IsWorker || top.SessionID == "" {
			return false
		}
		if !hasWID {
			return false
		}
		if hasSID {
			return top.ownsSessionWorkerPair(sid, wid)
		}
		if isMutation {
			return false
		}
		return top.ownsWorker(wid)

	case OwnerCoordinatorSession:
		if top.IsWorker || top.SessionID == "" {
			return false
		}
		if hasWID || hasLID {
			return false
		}
		if isMutation {
			return hasSID && sid == top.SessionID
		}
		if hasSID && sid != top.SessionID {
			return false
		}
		return true

	case OwnerSelfSession:
		if top.SessionID == "" {
			return false
		}
		if isMutation {
			if !hasSID || sid != top.SessionID {
				return false
			}
			if top.IsWorker {
				if (hasWID && wid != top.WorkerID) || (hasLID && lid != top.LegID) {
					return false
				}
			}
			return true
		}
		if hasSID && sid != top.SessionID {
			return false
		}
		if top.IsWorker {
			if hasWID && wid != top.WorkerID {
				return false
			}
			if hasLID && lid != top.LegID {
				return false
			}
		}
		return true

	default:
		return false
	}
}
