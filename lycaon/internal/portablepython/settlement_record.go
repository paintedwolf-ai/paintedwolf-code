package portablepython

import (
	"fmt"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/howl/shell"
	"github.com/lycaon/lycaon/internal/pythondocuments"
	"github.com/lycaon/lycaon/internal/pythonruntime"
)

const (
	// FileConflictReason names a settlement that was refused because a file
	// changed after the program read it.
	FileConflictReason = "file_conflict"
	// FileChangeRefusedReason names a settlement that was refused because a
	// change to a project file was refused.
	FileChangeRefusedReason = "file_change_refused"
	// DatabaseReplacedReason names a database that was removed or replaced
	// before a decided change could be saved in it.
	DatabaseReplacedReason = shell.ConflictRootReplaced
)

// SettlementCall is the tool call that a settlement belongs to. Changes that
// are finished after a stop are made in its name.
type SettlementCall struct {
	ToolCallID string `json:"tool_call_id,omitempty"`
	MessageID  string `json:"message_id,omitempty"`
	Profile    string `json:"profile,omitempty"`
	Turn       int    `json:"turn,omitempty"`
}

// SettlementScope names the project, session and roots a record belongs to.
type SettlementScope struct {
	ProjectID string   `json:"project_id,omitempty"`
	SessionID string   `json:"session_id,omitempty"`
	Targets   []string `json:"targets,omitempty"`
}

// Normalized returns a copy of s with sorted, deduplicated targets.
func (s SettlementScope) Normalized() SettlementScope {
	out := SettlementScope{ProjectID: strings.TrimSpace(s.ProjectID), SessionID: strings.TrimSpace(s.SessionID)}
	if len(s.Targets) > 0 {
		out.Targets = slices.Clone(s.Targets)
		slices.Sort(out.Targets)
		out.Targets = slices.Compact(out.Targets)
	}
	return out
}

// VerifyReplay refuses a caller that may not read a record of s.
func (s SettlementScope) VerifyReplay(caller SettlementScope) error {
	rec, cur := s.Normalized(), caller.Normalized()
	if rec.ProjectID != cur.ProjectID {
		return fmt.Errorf("settlement scope project mismatch: receipt=%q caller=%q", rec.ProjectID, cur.ProjectID)
	}
	if rec.SessionID != cur.SessionID {
		return fmt.Errorf("settlement scope session mismatch: receipt=%q caller=%q", rec.SessionID, cur.SessionID)
	}
	for _, target := range rec.Targets {
		if _, allowed := slices.BinarySearch(cur.Targets, target); !allowed {
			return fmt.Errorf("settlement scope target %q is not authorized for replay", target)
		}
	}
	return nil
}

// RecordedRoot is one database of a decided settlement and the image that holds
// its change.
type RecordedRoot struct {
	DatabaseRootOutcome
	Image shell.PreparedImage `json:"image"`
}

// SettlementRecord is the change of one program that goes through. It exists
// before anything is changed and ends when nothing is left to do. A repeated
// call reads it instead of running the program again.
type SettlementRecord struct {
	ExecutionID         string          `json:"-"`
	Scope               SettlementScope `json:"scope"`
	Call                SettlementCall  `json:"call"`
	Outcome             DatabaseOutcome `json:"-"`
	DiscardedStatements int             `json:"discarded_statements,omitempty"`
	Roots               []RecordedRoot  `json:"roots,omitempty"`
	// Files is read from the record's steps.
	Files *pythonruntime.SettlementReport `json:"-"`
}

// Databases is what a tool result reports of the program's databases, or nil
// when it changed none.
func (r SettlementRecord) Databases() *DatabaseSettlement {
	if len(r.Roots) == 0 && r.DiscardedStatements == 0 {
		return nil
	}
	out := &DatabaseSettlement{Outcome: r.Outcome, ExecutionID: r.ExecutionID, Roots: len(r.Roots), DiscardedStatements: r.DiscardedStatements}
	for _, root := range r.Roots {
		out.RootOutcomes = append(out.RootOutcomes, root.DatabaseRootOutcome)
		out.RestoreAvailable = out.RestoreAvailable || root.Outcome == DatabasePublished && root.RestoreAvailable
	}
	return out
}

// settle sets what the record says once its databases and files stand as they
// are. filesOpen tells that a file change has no end yet.
func (r *SettlementRecord) settle(filesOpen bool) {
	has := func(outcome DatabaseOutcome) bool {
		return slices.ContainsFunc(r.Roots, func(root RecordedRoot) bool { return root.Outcome == outcome })
	}
	switch {
	case filesOpen || has(DatabaseDecided):
		r.Outcome = DatabaseDecided
	case has(DatabaseIncomplete) || r.Files != nil && len(r.Files.Failed) > 0:
		r.Outcome = DatabaseIncomplete
	default:
		r.Outcome = DatabasePublished
	}
}

func settlementScope(req ToolRequest, rootSpecs []pythondocuments.RootSpec, databases []string) SettlementScope {
	targets := make([]string, 0, len(rootSpecs)+len(databases))
	for _, r := range rootSpecs {
		if r.ID != "" && !r.ReadOnly {
			targets = append(targets, "file:"+r.ID)
		}
	}
	for _, name := range databases {
		targets = append(targets, "db:"+name)
	}
	return SettlementScope{ProjectID: req.Settlement.ProjectID, SessionID: req.SessionID, Targets: targets}.Normalized()
}
