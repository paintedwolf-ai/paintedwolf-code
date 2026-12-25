package recordrelations

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
)

// CommandScope constrains which operations and relations a command surface may reach.
type CommandScope string

const (
	CommandScopeUnscoped CommandScope = ""
	CommandScopeRecords  CommandScope = "records"
)

// ValidCommandScope reports whether s is a supported command scope value.
func ValidCommandScope(s CommandScope) bool {
	return s == CommandScopeUnscoped || s == CommandScopeRecords
}

// Reasons a read that needs a person's approval was refused.
const (
	ApprovalDenied        = "approval_denied"
	ApprovalUnanswered    = "approval_unanswered"
	ApprovalRequired      = "approval_required"
	ApprovalOtherKinds    = "approval_other_kinds"
	ApprovalInTransaction = "approval_in_transaction"
)

// ErrAskDenied reports that a person refused the requested records.
var ErrAskDenied = errors.New("reading these records was denied")

// NotAvailableError reports a relation or scope request outside the actor's reach.
type NotAvailableError struct {
	Relation Name
	Kind     Kind
	Scope    string
	Reader   string
	Reason   string
}

func (e *NotAvailableError) Error() string {
	if e.Scope != "" {
		return fmt.Sprintf("record scope %q on %s is not available", e.Scope, e.Relation)
	}
	return fmt.Sprintf("record relation %s is not available", e.Relation)
}

// Topology carries the actor's session position, lineage, sandbox, root
// visibility and review assignment. Reach derives solely from these facts and
// never from tool names.
type Topology struct {
	SessionID           string
	RootSessionID       string
	LegID               string
	WorkerID            string
	SandboxID           string
	IsWorker            bool
	VisibleRoots        map[string]bool
	ReviewAssignments   map[string]bool
	ChildWorkerSessions map[string]string
}

// Reach pins an actor's effective record-kind, execution-capability, command-scope
// and topology authority for one invocation.
type Reach struct {
	// Kinds lists the allowed record kinds after profile narrowing and deny rules.
	// Nil means all five kinds are allowed.
	Kinds map[Kind]bool
	// DeniedKinds lists the kinds a rule withdrew, as distinct from kinds the
	// profile never granted.
	DeniedKinds map[Kind]bool
	AskKinds    map[Kind]bool
	// AdmitAsk returns nil once a person approves and ErrAskDenied when one
	// refuses. Any other error means that nobody decided.
	AdmitAsk         func(ctx context.Context, kinds []Kind, rels []Name) error
	CommandScope     CommandScope
	RootRelations    []string
	CommandExecution bool
	LoopbackProbe    bool
	Topology         Topology
	askDecided       bool
	askDenied        bool
	approvedAsk      map[Kind]bool
}

// AllKinds returns a fresh set containing all five closed record kinds.
func AllKinds() map[Kind]bool {
	out := make(map[Kind]bool, len(allKinds))
	for _, k := range allKinds {
		out[k] = true
	}
	return out
}

// ReaderRole returns who can read withheld records on behalf of this actor.
func (r Reach) ReaderRole() string {
	if r.Topology.IsWorker {
		return "coordinator"
	}
	return "person"
}

// AllowedKind reports whether k is within this actor's effective kind set.
func (r Reach) AllowedKind(k Kind) bool {
	if r.Kinds == nil {
		return ValidKind(k)
	}
	return r.Kinds[k]
}

// NeedsApproval reports whether an ask approval rule applies to k.
func (r Reach) NeedsApproval(k Kind) bool {
	return r.AskKinds != nil && r.AskKinds[k] && (r.approvedAsk == nil || !r.approvedAsk[k])
}

// CheckAskScope asks for every requested kind that still needs approval, in one
// question, before any reader runs. A person decides at most once for an
// invocation: the decision covers only the kinds they reviewed, and a later
// kind is refused without a second question. No answer is not a decision, so a
// later read may ask again. Ask only while no statement time runs and no
// transaction is open.
func (r *Reach) CheckAskScope(ctx context.Context, kinds []Kind, rels []Name) error {
	if r == nil {
		return nil
	}
	pending := r.pendingApproval(kinds)
	if len(pending) == 0 {
		return nil
	}
	rels = slices.DeleteFunc(slices.Clone(rels), func(rel Name) bool { return rel == "" })
	slices.Sort(rels)
	rels = slices.Compact(rels)
	var first Name
	if len(rels) > 0 {
		first = rels[0]
	}
	if r.askDecided || r.AdmitAsk == nil {
		return r.unapproved(pending[0], first, ApprovalRequired)
	}
	if err := r.AdmitAsk(ctx, pending, rels); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if !errors.Is(err, ErrAskDenied) {
			return r.unapproved(pending[0], first, ApprovalUnanswered)
		}
		r.askDecided, r.askDenied = true, true
		return r.unapproved(pending[0], first, ApprovalDenied)
	}
	r.askDecided = true
	if r.approvedAsk == nil {
		r.approvedAsk = map[Kind]bool{}
	}
	for _, k := range pending {
		r.approvedAsk[k] = true
	}
	return nil
}

// RequireApproval refuses a read of kind that still needs approval, without
// asking. absent is the reason to give while nobody has decided.
func (r *Reach) RequireApproval(kind Kind, rel Name, absent string) error {
	if r == nil || !r.NeedsApproval(kind) {
		return nil
	}
	return r.unapproved(kind, rel, absent)
}

func (r *Reach) pendingApproval(kinds []Kind) []Kind {
	var pending []Kind
	for _, k := range kinds {
		if r.NeedsApproval(k) && !slices.Contains(pending, k) {
			pending = append(pending, k)
		}
	}
	slices.Sort(pending)
	return pending
}

func (r *Reach) unapproved(kind Kind, rel Name, absent string) *NotAvailableError {
	reason := absent
	switch {
	case r.askDenied:
		reason = ApprovalDenied
	case r.askDecided:
		reason = ApprovalOtherKinds
	}
	return &NotAvailableError{Relation: rel, Kind: kind, Reader: r.ReaderRole(), Reason: reason}
}

// AllowedRootOwner reports whether owner is expanded by RootRelations.
func (r Reach) AllowedRootOwner(owner string) bool {
	return slices.Contains(r.RootRelations, owner)
}

// RecordsCommandForm declares one command form admitted under command_scope: records.
// Shared between records-scope dispatch/preparation and command form tables.
type RecordsCommandForm struct {
	Name                 string
	ManagedDatabaseOnly  bool
	RequireQuietFlag     bool
	SkillReadOnlyTargets bool
}

var recordsCommandForms = []RecordsCommandForm{
	{Name: "sqlite3", ManagedDatabaseOnly: true},
	{Name: "cat", SkillReadOnlyTargets: true},
	{Name: "head", SkillReadOnlyTargets: true},
	{Name: "sed", RequireQuietFlag: true, SkillReadOnlyTargets: true},
}

// LookupRecordsCommandForm returns the typed records-scope form policy for name.
func LookupRecordsCommandForm(name string) (RecordsCommandForm, bool) {
	for _, f := range recordsCommandForms {
		if f.Name == name {
			return f, true
		}
	}
	return RecordsCommandForm{}, false
}

// CanReadObject decides whether the actor may read the relation the catalog
// declares as name, or a root database's own object of that name when it
// declares none. isRootDB is false for the records database. The decision
// depends only on the catalog and this Reach, never on whether rows exist, so
// hidden objects leak no existence signal.
func (r Reach) CanReadObject(name string, isRootDB bool) (bool, *NotAvailableError) {
	rel, isRecord := Lookup(name)
	if !isRecord {
		return r.CanReadSaved(name, isRootDB)
	}
	// An explicit denial holds for every relation of the kind, including one a
	// profile admits by capability without granting the kind.
	if r.DeniedKinds[rel.Kind] {
		return false, &NotAvailableError{
			Relation: rel.Name,
			Kind:     rel.Kind,
			Reader:   r.ReaderRole(),
			Reason:   "withheld_kind",
		}
	}
	// Effectful producer-starting relations require their declared capability.
	switch rel.ExecutionCapability {
	case ExecutionNone:
	case ExecutionCommand:
		if !r.CommandExecution || r.CommandScope == CommandScopeRecords {
			return false, &NotAvailableError{
				Relation: rel.Name,
				Kind:     rel.Kind,
				Reader:   r.ReaderRole(),
				Reason:   "execution_capability",
			}
		}
	case ExecutionLoopbackProbe:
		if !r.LoopbackProbe {
			return false, &NotAvailableError{
				Relation: rel.Name,
				Kind:     rel.Kind,
				Reader:   r.ReaderRole(),
				Reason:   "execution_capability",
			}
		}
		// Loopback-probe reach explicitly admits endpoint_readiness even when
		// the profile omits the broader sandbox kind (for example web_research).
		return true, nil
	}
	if r.CommandScope == CommandScopeRecords && isRootDB {
		if !r.AllowedRootOwner(rel.Owner) {
			return false, &NotAvailableError{
				Relation: rel.Name,
				Kind:     rel.Kind,
				Reader:   r.ReaderRole(),
				Reason:   "command_scope",
			}
		}
	}
	if !r.AllowedKind(rel.Kind) {
		return false, &NotAvailableError{
			Relation: rel.Name,
			Kind:     rel.Kind,
			Reader:   r.ReaderRole(),
			Reason:   "withheld_kind",
		}
	}
	return true, nil
}

// CanReadSaved decides whether the actor may read an object that is no record
// relation, whatever its name.
func (r Reach) CanReadSaved(name string, isRootDB bool) (bool, *NotAvailableError) {
	if r.CommandScope != CommandScopeRecords || !isRootDB {
		return true, nil
	}
	return false, &NotAvailableError{
		Relation: Name(name),
		Kind:     RootKind,
		Reader:   r.ReaderRole(),
		Reason:   "command_scope",
	}
}

// CheckWidening validates a requested hidden scope value on observations.
// Root sessions may request "project" or "all"; workers are refused.
func (r Reach) CheckWidening(rel Name, scopeVal string) *NotAvailableError {
	if rel != Observations {
		return nil
	}
	s := strings.TrimSpace(scopeVal)
	if s == "" || s == "session" {
		return nil
	}
	if (s == "project" || s == "all") && !r.Topology.IsWorker {
		return nil
	}
	return &NotAvailableError{
		Relation: rel,
		Kind:     SessionKind,
		Scope:    s,
		Reader:   r.ReaderRole(),
		Reason:   "scope_widening",
	}
}

// workerNarrowedIDs maps every relation whose rows narrow to the asking worker
// by definition to the exact-id columns that can address one record. A worker
// query without one of these equalities reads its own rows without a withheld
// gap; an exact-id lookup naming another worker's record reports withheld.
var workerNarrowedIDs = map[Name][]string{
	Workers:        {"worker_id", "latest_task_id", "child_session_id"},
	WorkerRounds:   {"worker_id", "overlay_id", "result_handle"},
	WorkerReports:  {"task_id"},
	WorkerPaths:    {"task_id"},
	OverlayPaths:   {"overlay_id", "worker_id"},
	ReviewSubjects: {"assignment_id"},
}

// WorkerNarrowedRelations returns every relation that narrows to the asking
// worker by definition, in name order.
func WorkerNarrowedRelations() []Name {
	out := make([]Name, 0, len(workerNarrowedIDs))
	for rel := range workerNarrowedIDs {
		out = append(out, rel)
	}
	slices.Sort(out)
	return out
}

// WorkerNarrowedIDColumns returns the exact-id columns for a worker-narrowed
// relation, or nil if rel does not narrow to the asking worker.
func WorkerNarrowedIDColumns(rel Name) []string {
	cols := workerNarrowedIDs[rel]
	if len(cols) == 0 {
		return nil
	}
	return slices.Clone(cols)
}

// IsWorkerNarrowed reports whether rel narrows to the asking worker by definition.
func IsWorkerNarrowed(rel Name) bool {
	_, ok := workerNarrowedIDs[rel]
	return ok
}

// AsksWorkerRecordByID reports whether req addresses a worker-narrowed relation
// by at least one of its exact identifier columns.
func AsksWorkerRecordByID(rel Name, req Request) bool {
	for _, col := range workerNarrowedIDs[rel] {
		if v, ok := req.Equal[col].(string); ok && strings.TrimSpace(v) != "" {
			return true
		}
	}
	return false
}

// MatchesRequestedWorkerRecordID reports whether req asks for rel by one or
// more exact-id columns and every requested exact-id value matches the
// corresponding entry in values (ordered to match WorkerNarrowedIDColumns(rel)).
func MatchesRequestedWorkerRecordID(rel Name, req Request, values ...string) bool {
	matched := false
	for i, col := range workerNarrowedIDs[rel] {
		v, ok := req.Equal[col].(string)
		if !ok || strings.TrimSpace(v) == "" {
			continue
		}
		if i >= len(values) || strings.TrimSpace(values[i]) != v {
			return false
		}
		matched = true
	}
	return matched
}

// WithheldWorkerRecord returns the single anonymized withheld gap when a
// worker-narrowed relation excluded a row matching an exact-id lookup.
// Non-id queries return nil because those relations hold the worker's own rows
// by definition.
func WithheldWorkerRecord(rel Name, req Request, excluded bool) []Incomplete {
	if !excluded || !AsksWorkerRecordByID(rel, req) {
		return nil
	}
	return []Incomplete{{Reason: ReasonWithheld, Subject: string(rel), Count: 1}}
}

// FilterReadRows enforces the topology rule of rel's record kind before rows
// reach SQLite and reports whether the caller should be told that rows were
// withheld. A pushed equality may reduce reader work, never widen permitted
// rows. For relations that narrow to the asking worker by definition, dropping
// another worker's row reports withheld only when req asked by an exact id that
// matches the dropped row.
func (r Reach) FilterReadRows(rel Name, rows []ReadRow, req Request, scopeVal string) ([]ReadRow, bool) {
	if len(rows) == 0 {
		return rows, false
	}
	meta, ok := Lookup(string(rel))
	if !ok {
		return rows, false
	}
	cols := authorityColumns{
		session:    slices.Index(meta.Columns, "session_id"),
		leg:        slices.Index(meta.Columns, "leg_id"),
		worker:     slices.Index(meta.Columns, "worker_id"),
		root:       slices.Index(meta.Columns, "root_id"),
		assignment: slices.Index(meta.Columns, "assignment_id"),
		sandbox:    slices.Index(meta.Columns, "sandbox_id"),
	}
	idCols := workerNarrowedIDs[rel]
	var idIdx []int
	if len(idCols) > 0 {
		idIdx = make([]int, len(idCols))
		for i, col := range idCols {
			idIdx[i] = slices.Index(meta.Columns, col)
		}
	}
	widened := rel == Observations && !r.Topology.IsWorker && (scopeVal == "project" || scopeVal == "all")
	out := make([]ReadRow, 0, len(rows))
	droppedOther := false
	droppedWorker := false
	var idVals []string
	if len(idIdx) > 0 {
		idVals = make([]string, len(idIdx))
	}
	for _, row := range rows {
		permitted, workerOnly := r.rowReachDecision(meta, row.Values, cols, widened)
		if permitted {
			out = append(out, row)
			continue
		}
		if workerOnly {
			if len(idIdx) > 0 {
				for i, idx := range idIdx {
					idVals[i] = textAt(row.Values, idx)
				}
				if MatchesRequestedWorkerRecordID(rel, req, idVals...) {
					droppedWorker = true
				}
			}
		} else {
			droppedOther = true
		}
	}
	return out, droppedOther || droppedWorker
}

// authorityColumns holds the position of each identity a row can carry, or -1.
type authorityColumns struct {
	session, leg, worker, root, assignment, sandbox int
}

func textAt(row []any, idx int) string {
	if idx < 0 || idx >= len(row) {
		return ""
	}
	s, _ := row[idx].(string)
	return s
}

func (r Reach) rowReachDecision(meta Relation, row []any, cols authorityColumns, widened bool) (permitted bool, workerOnly bool) {
	top := r.Topology
	// Visible-root filter applies whenever a row carries a root_id and VisibleRoots is configured.
	if cols.root >= 0 && top.VisibleRoots != nil {
		if rid := textAt(row, cols.root); rid != "" && !top.VisibleRoots[rid] {
			return false, false
		}
	}
	sid := textAt(row, cols.session)
	wid := textAt(row, cols.worker)
	narrowed := top.IsWorker && IsWorkerNarrowed(meta.Name)
	switch meta.Kind {
	case SessionKind:
		if widened {
			return true, false
		}
		if !top.ownsSessionAndWorker(cols.session >= 0, sid, wid) {
			return false, false
		}
		if top.IsWorker {
			if lid := textAt(row, cols.leg); lid != "" && !top.ownsLeg(lid) {
				return false, false
			}
		}
	case CoordinationKind:
		if meta.Name == SharedFindings {
			return true, false
		}
		if top.IsWorker && cols.worker >= 0 && !top.ownsWorker(wid) {
			return false, narrowed
		}
		if !top.ownsSessionAndWorker(false, sid, wid) {
			return false, narrowed
		}
		if top.IsWorker {
			if lid := textAt(row, cols.leg); lid != "" && !top.ownsLeg(lid) {
				return false, narrowed
			}
		}
	case ReviewKind:
		if top.IsWorker {
			if cols.assignment < 0 || top.ReviewAssignments == nil {
				return false, narrowed
			}
			if aid := textAt(row, cols.assignment); aid == "" || !top.ReviewAssignments[aid] {
				return false, narrowed
			}
		}
		if !top.ownsSessionAndWorker(false, sid, wid) {
			return false, narrowed
		}
	case SandboxKind:
		if cols.sandbox >= 0 && !top.ownsSandbox(textAt(row, cols.sandbox)) {
			return false, false
		}
		if !top.ownsSessionAndWorker(cols.session >= 0, sid, wid) {
			return false, false
		}
	case RootKind:
		// Visible-root filter already enforced above.
	}
	return true, false
}

func (top Topology) ownsSessionAndWorker(requireSession bool, sid, wid string) bool {
	if requireSession && sid == "" {
		return false
	}
	if sid != "" && wid != "" {
		return top.ownsSessionWorkerPair(sid, wid)
	}
	if sid != "" && !top.ownsSession(sid) {
		return false
	}
	if wid != "" && !top.ownsWorker(wid) {
		return false
	}
	return true
}

func (top Topology) ownsSessionWorkerPair(sid, wid string) bool {
	if sid == "" || wid == "" {
		return false
	}
	if top.IsWorker {
		return top.SessionID != "" && sid == top.SessionID && top.WorkerID != "" && wid == top.WorkerID
	}
	if top.ChildWorkerSessions == nil {
		return false
	}
	expectedSess, ok := top.ChildWorkerSessions[wid]
	if !ok {
		return false
	}
	if expectedSess != "" {
		return sid == expectedSess
	}
	return top.SessionID != "" && sid == top.SessionID
}

func (top Topology) ownsSession(sid string) bool {
	if top.SessionID == "" || sid == "" {
		return false
	}
	if top.IsWorker {
		return sid == top.SessionID
	}
	if sid == top.SessionID {
		return true
	}
	for _, csid := range top.ChildWorkerSessions {
		if csid != "" && csid == sid {
			return true
		}
	}
	return false
}

func (top Topology) ownsWorker(wid string) bool {
	if wid == "" {
		return false
	}
	if top.IsWorker {
		return top.WorkerID != "" && wid == top.WorkerID
	}
	if top.ChildWorkerSessions == nil {
		return false
	}
	_, ok := top.ChildWorkerSessions[wid]
	return ok
}

func (top Topology) ownsLeg(lid string) bool {
	return lid != "" && top.LegID != "" && lid == top.LegID
}

func (top Topology) ownsSandbox(sb string) bool {
	return sb != "" && top.SandboxID != "" && sb == top.SandboxID
}
