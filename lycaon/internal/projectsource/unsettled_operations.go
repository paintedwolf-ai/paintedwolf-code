package projectsource

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"

	"github.com/lycaon/lycaon/internal/sourcebranch"
	"github.com/lycaon/lycaon/internal/sourceledger"
	"github.com/lycaon/lycaon/pkg/api"
)

// UnfinishedOperationError refuses an operation at a path that an earlier one
// changed in part. Unlike one that still runs, waiting does not end it.
type UnfinishedOperationError struct {
	Path string
}

func (e *UnfinishedOperationError) Error() string {
	return fmt.Sprintf("an earlier file operation at %q is not finished", e.Path)
}

func (e *UnfinishedOperationError) Unwrap() error { return ErrSourceBusy }

// sourceEntry addresses a file or folder in the record.
type sourceEntry struct {
	branch       sourcebranch.ID
	rootID, path string
}

// overlaps reports whether an operation on one entry touches the other: they
// are the same, or one is a folder above the other.
func (e sourceEntry) overlaps(other sourceEntry) bool {
	return e.branch.String() == other.branch.String() && e.rootID == other.rootID && overlappingSourcePaths(e.path, other.path)
}

func overlappingEntry(held, asked []sourceEntry) (sourceEntry, bool) {
	for _, entry := range held {
		for _, other := range asked {
			if entry.overlaps(other) {
				return entry, true
			}
		}
	}
	return sourceEntry{}, false
}

// recordEntries lists the places a record speaks of.
func recordEntries(in sourceledger.RecordInput) []sourceEntry {
	var out []sourceEntry
	if in.Path != "" {
		out = append(out, sourceEntry{in.BranchID, in.RootID, in.Path})
	}
	if in.FromPath != "" {
		from := in.FromRootID
		if from == "" {
			from = in.RootID
		}
		out = append(out, sourceEntry{in.BranchID, from, in.FromPath})
	}
	if in.MovedTo != nil {
		out = append(out, sourceEntry{in.MovedTo.BranchID, in.MovedTo.RootID, in.MovedTo.Path})
	}
	return out
}

// movedEntries lists the places the plan takes an entry from or brings one to.
func (p *sourceMutationPlan) movedEntries() []sourceEntry {
	var out []sourceEntry
	for _, in := range p.ledgerInputs("") {
		if in.Op == api.SourceChangeOpRename || in.Op == api.SourceChangeOpDelete || p.Kind == sourcePlanRestore {
			out = append(out, recordEntries(in)...)
		}
	}
	return out
}

// heldEntries lists the places that an unrecorded operation keeps busy. A
// failed move still holds the entry it took but not the place it never reached,
// which may have to be cleared before the move can end.
func (r *sourceMutationRow) heldEntries() []sourceEntry {
	if r.Status == SourceMutationFailed && r.Plan.Kind == sourcePlanRename {
		return []sourceEntry{{r.Plan.BranchID, r.Plan.RootID, r.Plan.FromPath}}
	}
	return append(r.Plan.movedEntries(), r.unread...)
}

// knownPlan reads a recorded plan as far as this version understands it. A plan
// that another version wrote differently holds the places it names and no
// others. Recover reports such an operation.
func knownPlan(raw string) (plan sourceMutationPlan, unread []sourceEntry) {
	if json.Unmarshal([]byte(raw), &plan) == nil {
		return plan, nil
	}
	var places struct {
		BranchID sourcebranch.ID `json:"branch_id"`
		RootID   string          `json:"root_id"`
		Path     string          `json:"path"`
		FromPath string          `json:"from_path"`
		ToPath   string          `json:"to_path"`
	}
	_ = json.Unmarshal([]byte(raw), &places)
	for _, path := range []string{places.Path, places.FromPath, places.ToPath} {
		if path != "" {
			unread = append(unread, sourceEntry{places.BranchID, places.RootID, path})
		}
	}
	return sourceMutationPlan{}, unread
}

// UnsettledOperation names an operation that moves, removes or restores an
// entry at the path, above it or below it, and has not been recorded. Empty
// means none. A caller ends that operation by its id, then asks again: the same
// id means that it cannot be ended now.
func (s *SourceMutationService) UnsettledOperation(ctx context.Context, projectID string, branch sourcebranch.ID, rootID, path string) (string, error) {
	rows, err := s.unsettledMoves(ctx, projectID)
	if err != nil {
		return "", err
	}
	asked := []sourceEntry{{branch, rootID, path}}
	for _, row := range rows {
		if _, held := overlappingEntry(row.heldEntries(), asked); held {
			return row.ID, nil
		}
	}
	return "", nil
}

// unsettledMoves lists the operations that move an entry and are not recorded,
// oldest first. A failed one counts while it holds the entry.
func (s *SourceMutationService) unsettledMoves(ctx context.Context, projectID string) ([]*sourceMutationRow, error) {
	if s.Journal.db == nil {
		return nil, nil
	}
	rows, err := s.Journal.db.QueryContext(ctx, `SELECT id, status, plan_json FROM source_mutations WHERE project_id=?
 AND (status IN (?,?) OR status=? AND CASE WHEN json_valid(plan_json) THEN COALESCE(json_extract(plan_json,'$.hold_started'),0)=1 END) ORDER BY rowid`,
		projectID, SourceMutationPrepared, SourceMutationFileApplied, SourceMutationFailed)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []*sourceMutationRow
	for rows.Next() {
		var raw string
		row := &sourceMutationRow{ProjectID: projectID}
		if err := rows.Scan(&row.ID, &row.Status, &raw); err != nil {
			return nil, err
		}
		row.Plan, row.unread = knownPlan(raw)
		out = append(out, row)
	}
	return out, rows.Err()
}

// settleStoppedMoves records the moves that changed the disk and then stopped,
// so a further move starts from recorded places. An operation that still runs
// is left to finish. One that cannot be finished keeps only its own paths
// busy, through requireSettledPaths.
func (s *SourceMutationService) settleStoppedMoves(ctx context.Context, projectID string) error {
	rows, err := s.unsettledMoves(ctx, projectID)
	if err != nil || len(rows) == 0 {
		return err
	}
	memory, err := newSourceOperationMemory()
	if err != nil {
		return err
	}
	for _, row := range rows {
		if !row.Status.IsInFlight() || row.unread != nil || len(row.Plan.movedEntries()) == 0 || s.Paths.running(row.Plan) {
			continue
		}
		if err := s.recoverOne(ctx, row, memory); err != nil {
			slog.WarnContext(ctx, "finish an earlier file operation", "operation_id", row.ID, "err", err)
		}
	}
	return nil
}

// requireSettledPaths refuses an operation on paths that an earlier one still
// moves. The caller holds its paths, so the earlier one no longer runs.
func (s *SourceMutationService) requireSettledPaths(ctx context.Context, operationID, projectID string, records []sourceledger.RecordInput) error {
	rows, err := s.unsettledMoves(ctx, projectID)
	if err != nil || len(rows) == 0 {
		return err
	}
	var asked []sourceEntry
	for _, in := range records {
		asked = append(asked, recordEntries(in)...)
	}
	for _, row := range rows {
		if row.ID == operationID {
			continue
		}
		if entry, held := overlappingEntry(row.heldEntries(), asked); held {
			return &UnfinishedOperationError{Path: entry.path}
		}
	}
	return nil
}
