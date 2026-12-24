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
	// WriteKinds lists the record kinds the profile grants for writes, after
	// narrowing and overlay translation. Nil or empty grants none. A deny rule is
	// in DeniedKinds alone.
	WriteKinds map[Kind]bool
	// AllowedWriteOperations, when non-nil, narrows authorized writes to the
	// listed catalog operation IDs within WriteKinds.
	AllowedWriteOperations map[string]bool
	// DeniedWriteOperations lists catalog operation IDs explicitly withheld
	// (for example path_reservations.* from a released handoff_* denial).
	DeniedWriteOperations map[string]bool
	// DeniedKinds lists every kind an approval rule denies. A denied kind can be
	// neither read nor written, except coordination inside an open topology:
	// there the rule bars only new rounds.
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

// InCoordinationTopology reports whether this actor is a worker or a
// coordinator with workers.
func (top Topology) InCoordinationTopology() bool {
	return top.IsWorker || len(top.ChildWorkerSessions) > 0
}

// AllowedKind reports whether k is within this actor's effective kind set.
// An actor in a coordination topology always reads the coordination kind.
func (r Reach) AllowedKind(k Kind) bool {
	if k == CoordinationKind && r.Topology.InCoordinationTopology() {
		return true
	}
	if r.Kinds == nil {
		return ValidKind(k)
	}
	return r.Kinds[k]
}

// AllowedWriteKind reports whether k is within this actor's effective write
// kind set. A writer must always be able to read the kind it writes, and an
// absent write grant confers no write authority.
func (r Reach) AllowedWriteKind(k Kind) bool {
	if !r.AllowedKind(k) {
		return false
	}
	return r.WriteKinds[k]
}

// AllowedWriteOperation reports whether opID on kind k is permitted after
// kind ceilings, explicit operation allowlists, and operation denials.
func (r Reach) AllowedWriteOperation(k Kind, opID string) bool {
	if !r.AllowedWriteKind(k) {
		return false
	}
	return r.admitsOperation(opID)
}

func (r Reach) admitsOperation(opID string) bool {
	return !r.DeniedWriteOperations[opID] && (r.AllowedWriteOperations == nil || r.AllowedWriteOperations[opID])
}

// denies reports whether a rule withdraws kind k from this actor.
func (r Reach) denies(k Kind) bool {
	return r.DeniedKinds[k] && (k != CoordinationKind || !r.Topology.InCoordinationTopology())
}

// NeedsApproval reports whether an ask approval rule applies to k.
// An actor in a coordination topology reads the coordination kind with no approval.
func (r Reach) NeedsApproval(k Kind) bool {
	if k == CoordinationKind && r.Topology.InCoordinationTopology() {
		return false
	}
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

// CanRead reports whether the actor may read relation name in the database that
// serves it. A kind that asks first counts: the read itself brings the question.
func (r Reach) CanRead(name Name) bool {
	rel, ok := Lookup(string(name))
	if !ok {
		return false
	}
	allowed, _ := r.CanReadObject(string(name), rel.Database == RootDatabase)
	return allowed
}

// CanReadObject decides whether the actor may read object name on either a
// root database (isRootDB=true) or the reserved records database (isRootDB=false).
// The decision depends only on the catalog and this Reach — never on whether
// rows exist — so hidden objects leak no existence signal.
func (r Reach) CanReadObject(name string, isRootDB bool) (bool, *NotAvailableError) {
	rel, isRecord := Lookup(name)
	if !isRecord {
		if r.CommandScope == CommandScopeRecords && isRootDB {
			return false, &NotAvailableError{
				Relation: Name(name),
				Kind:     RootKind,
				Reader:   r.ReaderRole(),
				Reason:   "command_scope",
			}
		}
		return true, nil
	}
	// An explicit denial holds for every relation of the kind, including one a
	// profile admits by capability without granting the kind.
	if r.denies(rel.Kind) {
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

// FilterRows enforces the topology rule of rel's record kind before rows reach
// SQLite. A pushed equality may reduce reader work, never widen permitted rows.
func (r Reach) FilterRows(rel Name, rows [][]any, scopeVal string) [][]any {
	return filterPermitted(r, rel, rows, func(row []any) []any { return row }, scopeVal)
}

// FilterReadRows is FilterRows for rows that carry their own untrusted flag.
func (r Reach) FilterReadRows(rel Name, rows []ReadRow, scopeVal string) []ReadRow {
	return filterPermitted(r, rel, rows, func(row ReadRow) []any { return row.Values }, scopeVal)
}

func filterPermitted[R any](r Reach, rel Name, rows []R, values func(R) []any, scopeVal string) []R {
	if len(rows) == 0 {
		return rows
	}
	meta, ok := Lookup(string(rel))
	if !ok {
		return rows
	}
	cols := authorityColumns{
		session:    slices.Index(meta.Columns, "session_id"),
		leg:        slices.Index(meta.Columns, "leg_id"),
		worker:     slices.Index(meta.Columns, "worker_id"),
		root:       slices.Index(meta.Columns, "root_id"),
		assignment: slices.Index(meta.Columns, "assignment_id"),
		sandbox:    slices.Index(meta.Columns, "sandbox_id"),
	}
	widened := rel == Observations && !r.Topology.IsWorker && (scopeVal == "project" || scopeVal == "all")
	out := make([]R, 0, len(rows))
	for _, row := range rows {
		if r.rowPermitted(meta, values(row), cols, widened) {
			out = append(out, row)
		}
	}
	return out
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

func (r Reach) rowPermitted(meta Relation, row []any, cols authorityColumns, widened bool) bool {
	top := r.Topology
	// Visible-root filter applies whenever a row carries a root_id and VisibleRoots is configured.
	if cols.root >= 0 && top.VisibleRoots != nil {
		if rid := textAt(row, cols.root); rid != "" && !top.VisibleRoots[rid] {
			return false
		}
	}
	sid := textAt(row, cols.session)
	wid := textAt(row, cols.worker)
	switch meta.Kind {
	case SessionKind:
		if widened {
			return true
		}
		if !top.ownsSessionAndWorker(cols.session >= 0, sid, wid) {
			return false
		}
		if top.IsWorker {
			if lid := textAt(row, cols.leg); lid != "" && !top.ownsLeg(lid) {
				return false
			}
		}
	case CoordinationKind:
		if meta.Name == SharedFindings {
			return true
		}
		if top.IsWorker && cols.worker >= 0 && !top.ownsWorker(wid) {
			return false
		}
		if !top.ownsSessionAndWorker(false, sid, wid) {
			return false
		}
		if top.IsWorker {
			if lid := textAt(row, cols.leg); lid != "" && !top.ownsLeg(lid) {
				return false
			}
		}
	case ReviewKind:
		if top.IsWorker {
			if cols.assignment < 0 || top.ReviewAssignments == nil {
				return false
			}
			if aid := textAt(row, cols.assignment); aid == "" || !top.ReviewAssignments[aid] {
				return false
			}
		}
		if !top.ownsSessionAndWorker(false, sid, wid) {
			return false
		}
	case SandboxKind:
		if cols.sandbox >= 0 && !top.ownsSandbox(textAt(row, cols.sandbox)) {
			return false
		}
		if !top.ownsSessionAndWorker(cols.session >= 0, sid, wid) {
			return false
		}
	case RootKind:
		// Visible-root filter already enforced above.
	}
	return true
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
