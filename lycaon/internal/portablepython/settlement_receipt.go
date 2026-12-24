package portablepython

import (
	"fmt"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/howl/shell"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/pythondocuments"
	"github.com/lycaon/lycaon/internal/pythonruntime"
)

// CommitKind classifies a settlement receipt's commit shape.
type CommitKind string

const (
	CommitKindRootOnly CommitKind = "root_only"
	CommitKindFileOnly CommitKind = "file_only"
	CommitKindMixed    CommitKind = "mixed"
)

// SettlementScope names the project, session and roots a receipt belongs to.
type SettlementScope struct {
	ProjectID string   `json:"project_id,omitempty"`
	SessionID string   `json:"session_id,omitempty"`
	Targets   []string `json:"targets,omitempty"`
}

// Normalized returns a copy of s with sorted, deduplicated targets.
func (s SettlementScope) Normalized() SettlementScope {
	out := SettlementScope{
		ProjectID: strings.TrimSpace(s.ProjectID),
		SessionID: strings.TrimSpace(s.SessionID),
	}
	if len(s.Targets) > 0 {
		out.Targets = slices.Clone(s.Targets)
		slices.Sort(out.Targets)
		out.Targets = slices.Compact(out.Targets)
	}
	return out
}

// VerifyReplay refuses a caller that may not finish or read a receipt of s.
func (s SettlementScope) VerifyReplay(caller SettlementScope) error {
	rec := s.Normalized()
	cur := caller.Normalized()
	if rec.ProjectID != cur.ProjectID {
		return fmt.Errorf("settlement scope project mismatch: receipt=%q caller=%q", rec.ProjectID, cur.ProjectID)
	}
	if rec.SessionID != cur.SessionID {
		return fmt.Errorf("settlement scope session mismatch: receipt=%q caller=%q", rec.SessionID, cur.SessionID)
	}
	if len(rec.Targets) > 0 {
		allowed := make(map[string]bool, len(cur.Targets))
		for _, t := range cur.Targets {
			allowed[t] = true
		}
		for _, t := range rec.Targets {
			if !allowed[t] {
				return fmt.Errorf("settlement scope target %q is not authorized for replay", t)
			}
		}
	}
	return nil
}

// PlannedRoot is one database change in the intent. Recovery compares it with
// the commits the database holds.
type PlannedRoot struct {
	Root            string   `json:"root"`
	OperationID     string   `json:"operation_id"`
	PriorGeneration int64    `json:"prior_generation"`
	Objects         []string `json:"objects,omitempty"`
	Destructive     bool     `json:"destructive,omitempty"`
	Digest          string   `json:"digest,omitempty"`
}

// SettlementDecision is what became of one program's changes, so a repeated
// call or a restart reads it instead of running the program again.
type SettlementDecision struct {
	ExecutionID         string                          `json:"-"`
	Scope               SettlementScope                 `json:"scope"`
	Kind                CommitKind                      `json:"kind"`
	Decision            DatabaseOutcome                 `json:"-"`
	Code                policycode.Code                 `json:"code,omitzero"`
	Reason              string                          `json:"reason,omitempty"`
	Objects             []string                        `json:"objects,omitempty"`
	DiscardedStatements int                             `json:"discarded_statements,omitempty"`
	PlannedRoots        []PlannedRoot                   `json:"planned_roots,omitempty"`
	RootOutcomes        []DatabaseRootOutcome           `json:"root_outcomes,omitempty"`
	RestoreAvailable    bool                            `json:"restore_available,omitempty"`
	FileReport          *pythonruntime.SettlementReport `json:"file_report,omitempty"`
	CommittedSteps      []string                        `json:"committed_steps,omitempty"`
}

// unfinishedOutcomes are the outcomes that leave work for a later call.
var unfinishedOutcomes = []DatabaseOutcome{DatabaseCommitting, DatabaseOverlayPending}

func (d SettlementDecision) unfinished() bool {
	return slices.Contains(unfinishedOutcomes, d.Decision)
}

// ToDatabaseSettlement returns the part of the receipt a tool result reports.
func (d SettlementDecision) ToDatabaseSettlement() *DatabaseSettlement {
	return &DatabaseSettlement{
		Outcome:             d.Decision,
		ExecutionID:         d.ExecutionID,
		Roots:               len(d.RootOutcomes),
		DiscardedStatements: d.DiscardedStatements,
		RootOutcomes:        append([]DatabaseRootOutcome(nil), d.RootOutcomes...),
		OverlayPending:      d.Decision == DatabaseOverlayPending,
		RestoreAvailable:    d.RestoreAvailable,
		Code:                d.Code,
		Reason:              d.Reason,
		Objects:             append([]string(nil), d.Objects...),
		CommittedSteps:      append([]string(nil), d.CommittedSteps...),
	}
}

func stagedFileEffectsFromMutations(mutations []pythondocuments.StagedFileMutation) []shell.StagedFileEffect {
	if len(mutations) == 0 {
		return nil
	}
	out := make([]shell.StagedFileEffect, 0, len(mutations))
	for _, m := range mutations {
		// The times themselves stay out: a repeated run may set the current time,
		// and one approval must still cover it.
		eff := shell.StagedFileEffect{
			Op:               m.Operation,
			RootID:           m.Target.RootID,
			Path:             m.Target.RelPath,
			Content:          m.Data,
			ExpectedRevision: fmt.Sprintf("%t:%s:%s", m.BaseRevision.Absent, m.BaseRevision.DiskSHA256, m.BaseRevision.DocumentRevision),
		}
		if m.Source != nil {
			eff.OldPath = m.Source.RelPath
		}
		out = append(out, eff)
	}
	return out
}

func copyReviewRecord(r shell.StagedReviewRecord) *shell.StagedReviewRecord {
	if r.Digest == "" {
		return nil
	}
	cp := r
	return &cp
}

func rootOperationID(execID, rootName string, total int) string {
	if total > 1 {
		return execID + ":" + rootName
	}
	return execID
}
