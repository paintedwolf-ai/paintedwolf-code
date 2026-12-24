package recordrelations

import (
	"context"
	"errors"
	"fmt"
	"maps"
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

// Narrow combines two limits on one command surface; the tighter one holds.
func (s CommandScope) Narrow(other CommandScope) CommandScope {
	if s == CommandScopeRecords || other == CommandScopeRecords {
		return CommandScopeRecords
	}
	return CommandScopeUnscoped
}

// Reasons a read that needs a person's approval was refused.
const (
	ApprovalDenied        = "approval_denied"
	ApprovalUnanswered    = "approval_unanswered"
	ApprovalRequired      = "approval_required"
	ApprovalOtherKinds    = "approval_other_kinds"
	ApprovalInTransaction = "approval_in_transaction"
)

// Reasons a worker was refused a relation it can never have rows of.
const (
	OnlyCoordinatorRows = "only_coordinator_rows"
	OnlyReviewerRows    = "only_reviewer_rows"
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

// ErrUnavailable reports that the profile or the approval rules that decide
// record access cannot be read. Records are then withheld.
var ErrUnavailable = errors.New("host records authority unavailable")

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
	// Withheld lists relations whose required tool the profile does not allow.
	Withheld map[Name]bool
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

// RecordsCommandForms names the command forms a reader of host records runs.
func RecordsCommandForms() []string {
	names := make([]string, 0, len(recordsCommandForms))
	for _, form := range recordsCommandForms {
		names = append(names, form.Name)
	}
	return names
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
	if r.DeniedKinds[rel.Kind] {
		return false, &NotAvailableError{
			Relation: rel.Name,
			Kind:     rel.Kind,
			Reader:   r.ReaderRole(),
			Reason:   "withheld_kind",
		}
	}
	if r.Withheld[rel.Name] {
		return false, &NotAvailableError{
			Relation: rel.Name,
			Kind:     rel.Kind,
			Reader:   r.ReaderRole(),
			Reason:   "required_tool",
		}
	}
	if reason := r.Topology.withoutRows(rel); reason != "" {
		return false, &NotAvailableError{
			Relation: rel.Name,
			Kind:     rel.Kind,
			Reader:   r.ReaderRole(),
			Reason:   reason,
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

// withoutRows names why the actor can never have rows of rel, or "".
func (top Topology) withoutRows(rel Relation) string {
	if !top.IsWorker {
		return ""
	}
	switch rel.WorkerRows {
	case WorkerRowsAny:
		return ""
	case WorkerRowsReviewAssignment:
		if len(top.ReviewAssignments) > 0 {
			return ""
		}
		return OnlyReviewerRows
	default:
		return OnlyCoordinatorRows
	}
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

// Width is how far a read of session records goes.
type Width int

const (
	// WidthOwned covers the session and its workers' sessions.
	WidthOwned Width = iota
	WidthSession
	WidthProject
	WidthAll
)

// Width reads the hidden scope value a relation was asked for. Only results
// widen, and never for a worker; ok is false for a value the caller may not use.
func (top Topology) Width(rel Name, asked string) (width Width, ok bool) {
	if rel != Observations && rel != ObservationLines {
		return WidthOwned, true
	}
	switch asked = strings.TrimSpace(asked); {
	case asked == "":
		return WidthOwned, true
	case asked == "session":
		return WidthSession, true
	case top.IsWorker:
		return WidthOwned, false
	case asked == "subtree":
		return WidthOwned, true
	case asked == "project":
		return WidthProject, true
	case asked == "all":
		return WidthAll, true
	default:
		return WidthOwned, false
	}
}

// CheckWidening refuses a hidden scope value the caller may not use.
func (r Reach) CheckWidening(rel Name, scopeVal string) *NotAvailableError {
	if _, ok := r.Topology.Width(rel, scopeVal); ok {
		return nil
	}
	return &NotAvailableError{
		Relation: rel,
		Kind:     SessionKind,
		Scope:    strings.TrimSpace(scopeVal),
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
	if r.Topology.withoutRows(meta) != "" {
		return nil
	}
	width, _ := r.Topology.Width(rel, scopeVal)
	out := make([]R, 0, len(rows))
	for _, row := range rows {
		if r.rowPermitted(meta, values(row), cols, width) {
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

func (r Reach) rowPermitted(meta Relation, row []any, cols authorityColumns, width Width) bool {
	top := r.Topology
	// Visible-root filter applies whenever a row carries a root_id and VisibleRoots is configured.
	// It knows this project's folders only: a read of every project is judged by the
	// reader, which asks each project for its own.
	if cols.root >= 0 && top.VisibleRoots != nil && width != WidthAll {
		if rid := textAt(row, cols.root); rid != "" && !top.VisibleRoots[rid] {
			return false
		}
	}
	sid := textAt(row, cols.session)
	wid := textAt(row, cols.worker)
	switch meta.Kind {
	case SessionKind:
		if width == WidthProject || width == WidthAll {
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
		if csid == sid {
			return true
		}
	}
	return false
}

// OwnedSessions lists the sessions whose records belong to the caller.
func (top Topology) OwnedSessions() []string {
	sessions := append(slices.Collect(maps.Values(top.ChildWorkerSessions)), top.SessionID)
	sessions = slices.DeleteFunc(sessions, func(sid string) bool { return !top.ownsSession(sid) })
	slices.Sort(sessions)
	return slices.Compact(sessions)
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
