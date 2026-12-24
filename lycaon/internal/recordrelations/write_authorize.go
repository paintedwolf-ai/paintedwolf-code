package recordrelations

import (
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

// admits reports whether op may be asked for at all in mode m.
func (m WriteMode) admits(op WriteOperation) bool {
	return m == WriteModeNormal || m == WriteModeAsk && op.Ask != AskNone
}

// opens reports whether mode m leaves any operation of w to ask for.
func (m WriteMode) opens(w *WriteSpec) bool {
	return m == WriteModeNormal || w != nil && slices.ContainsFunc(w.Operations, m.admits)
}

// ValidWriteMode reports whether m is one of the closed session write modes.
func ValidWriteMode(m WriteMode) bool {
	return slices.Contains(allWriteModes, m)
}

// WriteRefusalReason says why a write was refused before its service saw it.
type WriteRefusalReason string

const (
	ReasonReadOnlyRelation   WriteRefusalReason = "read_only_relation"
	ReasonWithheldKind       WriteRefusalReason = "withheld_kind"
	ReasonRoleDenied         WriteRefusalReason = "role_denied"
	ReasonOperationDenied    WriteRefusalReason = "operation_denied"
	ReasonUnknownOperation   WriteRefusalReason = "unknown_operation"
	ReasonOperationAmbiguous WriteRefusalReason = "operation_ambiguous"
	ReasonConflictClause     WriteRefusalReason = "conflict_clause"
	ReasonContextNotAllowed  WriteRefusalReason = "write_context_not_allowed"
	ReasonReadOnlyMode       WriteRefusalReason = "read_only"
	ReasonFormNotAllowed     WriteRefusalReason = "form_not_allowed"
	ReasonRowsArePermanent   WriteRefusalReason = "rows_are_permanent"
	ReasonCheckImmutable     WriteRefusalReason = "check_immutable"
	ReasonSchemaProtected    WriteRefusalReason = "schema_protected"
	ReasonHostOwnedColumn    WriteRefusalReason = "host_owned_column"
	ReasonNotOwnWorker       WriteRefusalReason = "not_own_worker"
	ReasonColumnNotAllowed   WriteRefusalReason = "column_not_allowed"
	// ReasonReferenceNotFound is also the answer for a row the actor may not
	// read, so that a refusal does not tell that it exists.
	ReasonReferenceNotFound WriteRefusalReason = "reference_not_found"
)

// WriteAttempt is one row a statement wants to write. Policy lives on Reach;
// the attempt carries only the statement's and the host's facts.
type WriteAttempt struct {
	Form WriteFormKind
	// Columns are the columns the statement names.
	Columns []string
	Values  map[string]any
	// Before is the row an update reads.
	Before map[string]any
	// TargetRow holds the row's session, worker, leg and job where it has them.
	TargetRow         map[string]any
	Context           WriteContext
	Mode              WriteMode
	HasConflictClause bool
}

// WriteDecision is the typed outcome of authorizing a write against Reach and
// the relation's WriteSpec.
type WriteDecision struct {
	Allowed bool
	// Reason is empty for an admitted write.
	Reason      WriteRefusalReason
	OperationID string
	Operation   WriteOperation
	OwnerRole   WriteOwnerScope
	Settles     SettlePoint
	Service     string
	Effect      EffectClass
	// Refusal is a *HostOwnedError or a *RequestInvalidError.
	Refusal error
}

func refuseWrite(rel Name, reason WriteRefusalReason, col string) WriteDecision {
	if reason == ReasonHostOwnedColumn {
		return WriteDecision{Reason: reason, Refusal: &HostOwnedError{Table: string(rel), Column: col}}
	}
	return WriteDecision{Reason: reason, Refusal: &RequestInvalidError{Table: string(rel), Reason: string(reason)}}
}

// CheckStatement refuses what no operation on rel admits, whatever its values
// and whoever asks. A statement is refused by it before it runs.
func (w *WriteSpec) CheckStatement(rel Name, form WriteFormKind, cols []string, conflict bool) error {
	if reason, col := w.statementRefusal(form, cols, conflict); reason != "" {
		return refuseWrite(rel, reason, col).Refusal
	}
	return nil
}

func (w *WriteSpec) statementRefusal(form WriteFormKind, cols []string, conflict bool) (WriteRefusalReason, string) {
	if conflict {
		return ReasonConflictClause, ""
	}
	if col, isHost := firstRelationHostColumn(w, cols); isHost {
		return ReasonHostOwnedColumn, col
	}
	permanent, immutable, known := false, false, false
	for _, op := range w.Operations {
		if writeFormAdmitted(op.Forms, form, cols) {
			return "", ""
		}
		permanent, immutable = permanent || op.PermanentRows, immutable || op.ImmutableRows
		known = known || slices.ContainsFunc(op.Forms, func(f WriteFormSpec) bool { return f.Kind == form })
	}
	switch {
	case form == WriteFormUpdate && (immutable || known):
		return ReasonCheckImmutable, ""
	case (form == WriteFormUpdate || form == WriteFormDelete) && permanent:
		return ReasonRowsArePermanent, ""
	default:
		return ReasonFormNotAllowed, ""
	}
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

// operationRefusal says why this actor may not use op at all, or nothing.
func (r Reach) operationRefusal(rel Relation, op WriteOperation) WriteRefusalReason {
	// A coordination deny rule bars new rounds and lets a running round finish.
	if r.DeniedKinds[rel.Kind] && (rel.Kind != CoordinationKind || !r.Topology.IsWorker || op.OpensNewRound) {
		return ReasonRoleDenied
	}
	if !r.AllowedWriteKind(rel.Kind) {
		return ReasonWithheldKind
	}
	if !r.AllowedWriteOperation(rel.Kind, op.ID) {
		return ReasonOperationDenied
	}
	return ""
}

// MayWrite reports whether some operation on rel is open to this actor in
// mode. The rows it may change are decided for each row.
func (r Reach) MayWrite(rel Relation, mode WriteMode) bool {
	return rel.Write != nil && slices.ContainsFunc(rel.Write.Operations, func(op WriteOperation) bool {
		_, owns := r.matchWriteOwner(op.Owner, nil)
		return owns && mode.admits(op) && r.operationRefusal(rel, op) == ""
	})
}

// AuthorizeWrite decides whether this actor may write one row of rel, and which
// declared operation the write is.
func (r Reach) AuthorizeWrite(rel Relation, req WriteAttempt) WriteDecision {
	refuse := func(reason WriteRefusalReason, col string) WriteDecision {
		return refuseWrite(rel.Name, reason, col)
	}
	if !req.Context.AdmitsWrite() {
		return refuse(ReasonContextNotAllowed, "")
	}
	if !req.Mode.opens(rel.Write) {
		return refuse(ReasonReadOnlyMode, "")
	}
	if rel.Write == nil {
		return refuse(ReasonReadOnlyRelation, "")
	}
	if reason, col := rel.Write.statementRefusal(req.Form, req.Columns, req.HasConflictClause); reason != "" {
		return refuse(reason, col)
	}
	op, reason, ok := rel.Write.ResolveOperation(req.Form, req.Columns, req.Values)
	if !ok {
		return refuse(reason, "")
	}
	if !req.Mode.admits(op) {
		return refuse(ReasonReadOnlyMode, "")
	}
	if reason := r.operationRefusal(rel, op); reason != "" {
		return refuse(reason, "")
	}
	ownerRule, ok := r.matchWriteOwner(op.Owner, req.TargetRow)
	if !ok {
		return refuse(ReasonNotOwnWorker, "")
	}
	if col, isHost := firstOwnerHostColumn(ownerRule, req.Columns); isHost {
		return refuse(ReasonHostOwnedColumn, col)
	}
	for _, col := range req.Columns {
		_, known := rel.Write.Columns[col]
		if !known || slices.Contains(ownerRule.ForbiddenColumns, col) {
			return refuse(ReasonColumnNotAllowed, col)
		}
	}
	changes := req.Form == WriteFormUpdate || req.Form == WriteFormDelete
	if !changes {
		for _, col := range ownerRule.RequiredColumns {
			if !slices.Contains(req.Columns, col) {
				return refuse(ReasonColumnNotAllowed, col)
			}
		}
	}
	var owns bool
	switch {
	case changes && rel.Write.OwnRows:
		owns = true
	case changes && rel.Write.JobColumn != "":
		owns = r.Topology.ownsJobRow(rel.Write.JobColumn, req.TargetRow)
	default:
		owns = r.Topology.ownsWriteTarget(ownerRule.Role, req.Form, req.TargetRow)
	}
	if !owns {
		return refuse(ReasonNotOwnWorker, "")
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

// ownsJobRow reports whether an existing row belongs to the worker's running job.
func (top Topology) ownsJobRow(column string, row map[string]any) bool {
	job, present, ok := extractBoundID(row, column)
	return present && ok && top.IsWorker && job == top.JobID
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
