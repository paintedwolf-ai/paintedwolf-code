package recordrelations

import (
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

// CanSeeCoordinationRow reports whether this caller may see a coordination or
// review row belonging to workerID (for workers, worker_paths, overlay_paths)
// or assignmentID (for review_subjects). Non-workers see all rows within their
// session; workers see only their own workerID or their assigned assignmentID.
func (top Topology) CanSeeCoordinationRow(rel Name, workerID, assignmentID string) bool {
	if !top.IsWorker {
		return true
	}
	switch rel {
	case ReviewSubjects:
		aid := strings.TrimSpace(assignmentID)
		return strings.TrimSpace(top.WorkerID) != "" && aid != "" && top.ReviewAssignments[aid]
	default:
		wid := strings.TrimSpace(workerID)
		return strings.TrimSpace(top.WorkerID) != "" && wid != "" && wid == strings.TrimSpace(top.WorkerID)
	}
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
	allowed := r.AllowedKind(rel.Kind)
	if r.CommandScope == CommandScopeRecords && isRootDB {
		allowed = allowed && r.AllowedRootOwner(rel.Owner)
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
		allowed = allowed && r.CommandExecution && r.CommandScope != CommandScopeRecords
	case ExecutionLoopbackProbe:
		// Readiness probes do not require the broader sandbox kind.
		allowed = r.LoopbackProbe
	}
	if !allowed {
		return false, &NotAvailableError{Relation: rel.Name, Kind: rel.Kind, Reader: r.ReaderRole()}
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
	}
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
	}
}

// FilterReadRows enforces the topology rule of rel's record kind before rows
// reach SQLite. A pushed equality may reduce reader work, never widen permitted rows.
// When the relation's completeness allows withheld gaps, it also returns a
// withheld coverage entry (with constant count 1, never the dropped-row count)
// whenever the limit applies to this caller or drops rows.
func (r Reach) FilterReadRows(rel Name, rows []ReadRow, scopeVal string) ([]ReadRow, []CoverageEntry) {
	meta, ok := Lookup(string(rel))
	if !ok {
		return rows, nil
	}
	if r.withholdsRelation(meta) {
		if meta.Completeness.Allows(ReasonWithheld) {
			return nil, []CoverageEntry{{Relation: meta.Name, Reason: ReasonWithheld, Subject: string(meta.Name), Count: 1}}
		}
		return nil, nil
	}
	if len(rows) == 0 {
		return rows, nil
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
		return nil, nil
	}
	width, _ := r.Topology.Width(rel, scopeVal)
	out := make([]ReadRow, 0, len(rows))
	for _, row := range rows {
		if r.rowPermitted(meta, row.Values, cols, width) {
			out = append(out, row)
		}
	}
	if len(out) < len(rows) && meta.Completeness.Allows(ReasonWithheld) {
		return out, []CoverageEntry{{Relation: meta.Name, Reason: ReasonWithheld, Subject: string(meta.Name), Count: 1}}
	}
	return out, nil
}

// withholdsRelation reports whether the caller's topology limits the whole
// relation regardless of whether any rows were produced.
func (r Reach) withholdsRelation(meta Relation) bool {
	if !r.Topology.IsWorker {
		return false
	}
	switch meta.Name {
	case Workflows:
		return true
	case Workers, WorkerPaths, OverlayPaths:
		return strings.TrimSpace(r.Topology.WorkerID) == ""
	case ReviewSubjects:
		return strings.TrimSpace(r.Topology.WorkerID) == "" || len(r.Topology.ReviewAssignments) == 0
	default:
		return false
	}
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
		if top.IsWorker && cols.worker >= 0 && !top.CanSeeCoordinationRow(meta.Name, wid, "") {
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
			if cols.assignment < 0 || !top.CanSeeCoordinationRow(ReviewSubjects, "", textAt(row, cols.assignment)) {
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
