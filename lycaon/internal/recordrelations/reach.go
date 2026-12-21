package recordrelations

import (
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

// RecordsCommandScopeAdmits decides whether a command_scope: records authority
// frame admits the resolved command without inspecting raw command text.
// Admitted forms:
//   - managed sqlite3 (never device files)
//   - cat, head, and sed -n exclusively on operands under @skills/
func RecordsCommandScopeAdmits(specName string, native bool, deviceDatabase bool, argv []string) bool {
	if !native {
		return false
	}
	switch specName {
	case "sqlite3":
		return !deviceDatabase
	case "cat", "head":
		return allSkillsOperands(argv[1:], false)
	case "sed":
		return allSkillsOperands(argv[1:], true)
	default:
		return false
	}
}

func allSkillsOperands(args []string, requireQuiet bool) bool {
	sawQuiet := !requireQuiet
	sawOperand := false
	endFlags := false
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if !endFlags && arg == "--" {
			endFlags = true
			continue
		}
		if !endFlags && strings.HasPrefix(arg, "-") && arg != "-" {
			if requireQuiet {
				if arg == "-n" || arg == "--quiet" || arg == "--silent" {
					sawQuiet = true
					continue
				}
				if arg == "-e" {
					i++
					continue
				}
				return false
			}
			if arg == "-n" {
				i++
				continue
			}
			if strings.HasPrefix(arg, "-n") {
				continue
			}
			return false
		}
		if requireQuiet && !sawOperand && !strings.HasPrefix(arg, "@skills/") {
			sawOperand = true
			continue
		}
		if !strings.HasPrefix(arg, "@skills/") || strings.Contains(arg, "..") {
			return false
		}
		sawOperand = true
	}
	return sawQuiet && sawOperand
}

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

// Topology carries the actor's session position, root visibility and review
// assignment. Reach derives solely from these facts and never from tool names.
type Topology struct {
	SessionID         string
	LegID             string
	WorkerID          string
	IsWorker          bool
	VisibleRoots      map[string]bool
	ReviewAssignments map[string]bool
}

// Reach pins an actor's effective record-kind, execution-capability, command-scope
// and topology authority for one invocation.
type Reach struct {
	// Kinds lists the allowed record kinds after profile narrowing and deny rules.
	// Nil means all five kinds are allowed.
	Kinds            map[Kind]bool
	AskKinds         map[Kind]bool
	CommandScope     CommandScope
	RootRelations    []string
	CommandExecution bool
	LoopbackProbe    bool
	Topology         Topology
}

// AllKinds returns a fresh set containing all five closed record kinds.
func AllKinds() map[Kind]bool {
	out := make(map[Kind]bool, len(Kinds))
	for _, k := range Kinds {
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
	return r.AskKinds != nil && r.AskKinds[k]
}

// AllowedRootOwner reports whether owner is expanded by RootRelations.
func (r Reach) AllowedRootOwner(owner string) bool {
	return slices.Contains(r.RootRelations, owner)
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
// FilterReadRows applies topology filtering to ReadRows while preserving each
// row's per-row untrusted flag.
func (r Reach) FilterReadRows(rel Name, rows []ReadRow, scopeVal string) []ReadRow {
	if len(rows) == 0 {
		return rows
	}
	meta, ok := Lookup(string(rel))
	if !ok {
		return rows
	}
	colPos := func(col string) int { return slices.Index(meta.Columns, col) }
	strAt := func(row []any, idx int) string {
		if idx < 0 || idx >= len(row) || row[idx] == nil {
			return ""
		}
		s, _ := row[idx].(string)
		return s
	}
	sessionIdx := colPos("session_id")
	legIdx := colPos("leg_id")
	workerIdx := colPos("worker_id")
	rootIdx := colPos("root_id")
	assignIdx := colPos("assignment_id")

	widened := rel == Observations && !r.Topology.IsWorker && (scopeVal == "project" || scopeVal == "all")
	out := make([]ReadRow, 0, len(rows))
	for _, row := range rows {
		if !r.rowPermitted(meta, row.Values, strAt, sessionIdx, legIdx, workerIdx, rootIdx, assignIdx, widened) {
			continue
		}
		out = append(out, row)
	}
	return out
}

func (r Reach) FilterRows(rel Name, rows [][]any, scopeVal string) [][]any {
	if len(rows) == 0 {
		return rows
	}
	meta, ok := Lookup(string(rel))
	if !ok {
		return rows
	}
	colPos := func(col string) int { return slices.Index(meta.Columns, col) }
	strAt := func(row []any, idx int) string {
		if idx < 0 || idx >= len(row) || row[idx] == nil {
			return ""
		}
		s, _ := row[idx].(string)
		return s
	}
	sessionIdx := colPos("session_id")
	legIdx := colPos("leg_id")
	workerIdx := colPos("worker_id")
	rootIdx := colPos("root_id")
	assignIdx := colPos("assignment_id")

	widened := rel == Observations && !r.Topology.IsWorker && (scopeVal == "project" || scopeVal == "all")
	out := make([][]any, 0, len(rows))
	for _, row := range rows {
		if !r.rowPermitted(meta, row, strAt, sessionIdx, legIdx, workerIdx, rootIdx, assignIdx, widened) {
			continue
		}
		out = append(out, row)
	}
	return out
}

func (r Reach) rowPermitted(
	meta Relation,
	row []any,
	strAt func([]any, int) string,
	sessionIdx, legIdx, workerIdx, rootIdx, assignIdx int,
	widened bool,
) bool {
	top := r.Topology
	// Visible-root filter applies whenever a row carries a root_id and VisibleRoots is configured.
	if rootIdx >= 0 && top.VisibleRoots != nil {
		if rid := strAt(row, rootIdx); rid != "" && !top.VisibleRoots[rid] {
			return false
		}
	}
	switch meta.Kind {
	case SessionKind:
		if widened {
			return true
		}
		if top.IsWorker {
			if sessionIdx >= 0 && top.SessionID != "" {
				if sid := strAt(row, sessionIdx); sid != "" && sid != top.SessionID {
					return false
				}
			}
			if legIdx >= 0 && top.LegID != "" {
				if lid := strAt(row, legIdx); lid != "" && lid != top.LegID {
					return false
				}
			}
			if workerIdx >= 0 && top.WorkerID != "" {
				if wid := strAt(row, workerIdx); wid != "" && wid != top.WorkerID {
					return false
				}
			}
		} else if sessionIdx >= 0 && top.SessionID != "" {
			if sid := strAt(row, sessionIdx); sid != "" && sid != top.SessionID {
				// Root session sees its own session and its workers (worker_id != "").
				if workerIdx < 0 || strAt(row, workerIdx) == "" {
					return false
				}
			}
		}
	case CoordinationKind:
		if meta.Name == SharedFindings {
			return true
		}
		if top.IsWorker && workerIdx >= 0 && top.WorkerID != "" {
			if wid := strAt(row, workerIdx); wid != "" && wid != top.WorkerID {
				return false
			}
		}
	case ReviewKind:
		if top.IsWorker {
			if assignIdx < 0 || top.ReviewAssignments == nil {
				return false
			}
			aid := strAt(row, assignIdx)
			if aid == "" || !top.ReviewAssignments[aid] {
				return false
			}
		}
	case RootKind, SandboxKind:
		// Root visibility already applied above; sandbox rows belong to this sandbox.
	}
	return true
}
