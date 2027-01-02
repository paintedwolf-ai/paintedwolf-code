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

// AdmitsWrite reports whether ctx is an interactive foreground context that may
// stage record writes.
func (c WriteContext) AdmitsWrite() bool {
	return c == WriteContextForegroundSQLite || c == WriteContextForegroundPython
}

// WriteMode is the session's mode for a statement.
type WriteMode string

const (
	WriteModeNormal WriteMode = "normal"
	WriteModeAsk    WriteMode = "ask"
)

// WriteModeFor is the write mode of a session that is, or is not, in Ask mode.
func WriteModeFor(ask bool) WriteMode {
	if ask {
		return WriteModeAsk
	}
	return WriteModeNormal
}

// admits reports whether op may be asked for at all in mode m.
func (m WriteMode) admits(op WriteOperation) bool {
	switch m {
	case WriteModeNormal:
		return true
	case WriteModeAsk:
		return op.Ask != AskNone
	}
	return false
}

// opens reports whether mode m leaves any operation of w to ask for.
func (m WriteMode) opens(w *WriteSpec) bool {
	return m == WriteModeNormal || w != nil && slices.ContainsFunc(w.Operations, m.admits)
}

// WriteRefusalReason says why a write was refused before its service saw it.
type WriteRefusalReason string

const (
	ReasonReadOnlyRelation   WriteRefusalReason = "read_only_relation"
	ReasonWriteKindWithheld  WriteRefusalReason = "withheld_kind"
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
	// A service refuses a changed worker that is gone, and a bound below zero.
	ReasonWorkerNotFound      WriteRefusalReason = "worker_not_found"
	ReasonInvalidResultsAhead WriteRefusalReason = "invalid_results_ahead"
	// ReasonResultUnknown is a result that this session has no worker for.
	ReasonResultUnknown WriteRefusalReason = "result_unknown"
	// ReasonPathOutsideFolders is a path that names no file in a project folder.
	ReasonPathOutsideFolders WriteRefusalReason = "path_outside_folders"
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

// HostFills reports whether the host gives col its value for the owner that
// writes, although another owner names it.
func (d WriteDecision) HostFills(col string) bool {
	return slices.ContainsFunc(d.Operation.Owner, func(rule WriteOwnerRule) bool {
		return rule.Role == d.OwnerRole && slices.Contains(rule.HostColumns, col)
	})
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
	if conflict {
		return refuseWrite(rel, ReasonConflictClause, "").Refusal
	}
	if hostCols := allRelationHostColumns(w, cols); len(hostCols) > 0 {
		return &HostOwnedError{
			Table:   string(rel),
			Column:  hostCols[0],
			Columns: hostCols,
			Allowed: w.AgentColumns(),
		}
	}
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
		if op.admitsForm(form, cols) {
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
// named columns, and (when declared) the closed typed discriminator in values.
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
		if op.admitsForm(form, cols) {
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
		if !ok || raw == nil {
			if op.Discriminator.Omitted {
				matched = append(matched, op)
			}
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
	if !r.AllowedKind(rel.Kind) {
		return ReasonWriteKindWithheld
	}
	if !r.WriteOperations[op.ID] {
		return ReasonOperationDenied
	}
	return ""
}

// MayWrite reports whether some operation on rel is open to this actor in
// mode, on a host whose bound services serves reports. The rows it may change
// are decided for each row.
func (r Reach) MayWrite(rel Relation, mode WriteMode, serves func(service string) bool) bool {
	return rel.Write != nil && slices.ContainsFunc(rel.Write.Operations, func(op WriteOperation) bool {
		return r.opens(rel, op, mode, serves) && slices.ContainsFunc(op.Owner, r.Topology.holds)
	})
}

// Operations lists the write operations that this actor may ask for. Values are
// decided for each row.
func (r Reach) Operations(mode WriteMode, serves func(service string) bool) []string {
	var out []string
	for _, rel := range compiled {
		if rel.Write == nil {
			continue
		}
		for _, op := range rel.Write.Operations {
			if r.opens(rel, op, mode, serves) && slices.ContainsFunc(op.Owner, r.Topology.holds) {
				out = append(out, op.ID)
			}
		}
	}
	slices.Sort(out)
	return out
}

// MayState is MayWrite for a statement of that form which names cols.
func (r Reach) MayState(rel Relation, form WriteFormKind, cols []string, mode WriteMode, serves func(service string) bool) bool {
	if rel.Write == nil {
		return false
	}
	if reason, _ := rel.Write.statementRefusal(form, cols, false); reason != "" {
		return false
	}
	return slices.ContainsFunc(rel.Write.Operations, func(op WriteOperation) bool {
		return op.admitsForm(form, cols) && r.opens(rel, op, mode, serves) &&
			slices.ContainsFunc(op.Owner, func(rule WriteOwnerRule) bool {
				reason, _ := rel.Write.ownerRefusal(rule, form, cols)
				return r.Topology.holds(rule) && reason == ""
			})
	})
}

// Statements lists the statements that rel takes from this actor, with the
// columns that each update may set.
func (r Reach) Statements(rel Relation, mode WriteMode, serves func(service string) bool) []string {
	if rel.Write == nil {
		return nil
	}
	var out []string
	for _, op := range rel.Write.Operations {
		for _, form := range op.Forms {
			text := form.statement()
			if text == "" || slices.Contains(out, text) {
				continue
			}
			if slices.ContainsFunc(op.Owner, func(rule WriteOwnerRule) bool {
				cols := form.Columns
				if form.Kind == WriteFormInsert {
					cols = rule.RequiredColumns
				}
				return r.MayState(rel, form.Kind, cols, mode, serves)
			}) {
				out = append(out, text)
			}
		}
	}
	return out
}

// statement is the form as a person would write it. An INSERT ... SELECT is an
// INSERT.
func (f WriteFormSpec) statement() string {
	switch f.Kind {
	case WriteFormInsert:
		return "`INSERT`"
	case WriteFormUpdate:
		return "`UPDATE (" + strings.Join(f.Columns, ", ") + ")`"
	case WriteFormDelete:
		return "`DELETE`"
	default:
		return ""
	}
}

// Refuses decides again whether a row that was admitted as one operation of rel
// is open to this actor in mode.
func (r Reach) Refuses(rel Relation, request WriteRequest, mode WriteMode) error {
	reason := ReasonUnknownOperation
	if rel.Write != nil {
		for _, op := range rel.Write.Operations {
			if op.ID != request.Operation {
				continue
			}
			if reason = r.operationRefusal(rel, op); reason == "" && !mode.admits(op) {
				reason = ReasonReadOnlyMode
			}
		}
	}
	if reason == "" {
		return nil
	}
	id, _ := request.ID.(string)
	return &RequestInvalidError{Table: string(rel.Name), Reason: string(reason), RowID: id}
}

func (r Reach) opens(rel Relation, op WriteOperation, mode WriteMode, serves func(service string) bool) bool {
	return mode.admits(op) && serves(op.Service) && r.operationRefusal(rel, op) == ""
}

// OnlyCoordinatorWrites reports whether the actor is a worker and the rows of
// rel are its coordinator's to change, whatever the worker's profile grants.
func (top Topology) OnlyCoordinatorWrites(rel Relation) bool {
	held := func(by Topology) bool {
		return rel.Write != nil && slices.ContainsFunc(rel.Write.Operations, func(op WriteOperation) bool {
			return slices.ContainsFunc(op.Owner, by.holds)
		})
	}
	return top.IsWorker && !held(top) && held(Topology{})
}

// DirectsWorkers reports whether a changed row of n starts, instructs or stops
// a worker.
func (n Name) DirectsWorkers() bool { return n == Workers || n == Instructions }

// holds reports whether the actor has the role that rule is for. Which rows it
// owns in that role is decided for each row. Only the coordinator starts,
// instructs and stops workers, so no worker holds a role of the coordinator.
func (top Topology) holds(rule WriteOwnerRule) bool {
	switch rule.Role {
	case OwnerWorkerLeg:
		return top.IsWorker
	case OwnerCoordinatorWorkers, OwnerCoordinatorSession:
		return !top.IsWorker
	default:
		return rule.Role == OwnerSelfSession
	}
}

// ownerRefusal says why a statement's columns are not open to one owner.
func (w *WriteSpec) ownerRefusal(rule WriteOwnerRule, form WriteFormKind, cols []string) (WriteRefusalReason, string) {
	if col, isHost := firstOwnerHostColumn(rule, cols); isHost {
		return ReasonHostOwnedColumn, col
	}
	for _, col := range cols {
		if _, known := w.Columns[col]; !known || slices.Contains(rule.ForbiddenColumns, col) {
			return ReasonColumnNotAllowed, col
		}
	}
	if form == WriteFormUpdate || form == WriteFormDelete {
		return "", ""
	}
	for _, col := range rule.RequiredColumns {
		if !slices.Contains(cols, col) {
			return ReasonColumnNotAllowed, col
		}
	}
	return "", ""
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
	if reason, col := rel.Write.ownerRefusal(ownerRule, req.Form, req.Columns); reason != "" {
		return refuse(reason, col)
	}
	changes := req.Form == WriteFormUpdate || req.Form == WriteFormDelete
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
	if top.SessionID == "" {
		return WriteOwnerRule{}, false
	}
	_, hasWID, _ := extractBoundID(targetRow, "worker_id")
	_, hasLID, _ := boundLeg(targetRow)
	var fallback *WriteOwnerRule
	for i := range rules {
		rule := rules[i]
		if !top.holds(rule) || rule.Role == OwnerWorkerLeg && top.WorkerID == "" {
			continue
		}
		fits := true
		switch rule.Role {
		case OwnerCoordinatorWorkers:
			fits = hasWID
		case OwnerCoordinatorSession:
			fits = !hasWID && !hasLID
		case OwnerWorkerLeg, OwnerSelfSession:
		}
		if fits {
			return rule, true
		}
		if fallback == nil {
			fallback = &rule
		}
	}
	if fallback != nil {
		return *fallback, true
	}
	return WriteOwnerRule{}, false
}

func (op WriteOperation) admitsForm(form WriteFormKind, cols []string) bool {
	for _, spec := range op.Forms {
		if spec.Kind != form {
			continue
		}
		if form != WriteFormUpdate {
			return true
		}
		if len(cols) == 0 {
			return false
		}
		// An update must name a discriminator it can set. Only a fixed
		// discriminator may select an operation from the existing row.
		if d := op.Discriminator; d != nil && slices.Contains(spec.Columns, d.Column) && !slices.Contains(cols, d.Column) {
			continue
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

func allRelationHostColumns(w *WriteSpec, cols []string) []string {
	var out []string
	seen := map[string]bool{}
	for _, col := range cols {
		if w.IsHostColumn(col) && !seen[col] {
			seen[col] = true
			out = append(out, col)
		}
	}
	return out
}

// AgentColumns returns the sorted list of agent-writable column names for w.
func (w *WriteSpec) AgentColumns() []string {
	if w == nil {
		return nil
	}
	var out []string
	for col, spec := range w.Columns {
		if spec.Authority == ColumnAgent {
			out = append(out, col)
		}
	}
	slices.Sort(out)
	return out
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

// boundLeg reads the row's leg. A worker need not have a leg, so a NULL leg is
// none.
func boundLeg(row map[string]any) (val string, present bool, ok bool) {
	if raw, exists := row["leg_id"]; exists && raw == nil {
		return "", false, true
	}
	return extractBoundID(row, "leg_id")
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
	lid, hasLID, okLID := boundLeg(targetRow)
	if !okSID || !okWID || !okLID {
		return false
	}

	isMutation := form == WriteFormUpdate || form == WriteFormDelete
	if isMutation && len(targetRow) == 0 {
		return false
	}

	switch role {
	case OwnerWorkerLeg:
		if !top.IsWorker || top.SessionID == "" || top.WorkerID == "" {
			return false
		}
		if isMutation {
			return hasSID && hasWID && sid == top.SessionID && wid == top.WorkerID &&
				(!hasLID || lid == top.LegID)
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
		// A new row names its worker by id or name. Its service finds that worker
		// among the session's own, those that this command started included.
		return !isMutation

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
