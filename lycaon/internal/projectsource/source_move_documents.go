package projectsource

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/sourcebranch"
	"github.com/lycaon/lycaon/internal/sourcefeed"
	"github.com/lycaon/lycaon/internal/sourceledger"
	"github.com/lycaon/lycaon/pkg/api"
)

// UnsavedTextError refuses a move onto unsaved text. The destination has no
// file then, so the file system alone would let the move through.
type UnsavedTextError struct {
	// Path is the first document in the way, Others the number of further ones.
	Path   string
	Others int
}

func (e *UnsavedTextError) Error() string {
	return fmt.Sprintf("%q has no file but holds unsaved text in the editor", e.Path)
}

func (e *UnsavedTextError) Unwrap() error { return ErrSourceExists }

// admitMove runs where the operation holds its paths and nothing has changed
// yet, for the first request and for each repetition.
func (s *SourceMutationService) admitMove(ctx context.Context, row *sourceMutationRow) error {
	records := row.Plan.ledgerInputs(row.ID)
	if err := requireSettledMove(ctx, s.Journal.db, row, records); err != nil {
		return err
	}
	for _, record := range records {
		if err := s.CheckMove(ctx, record, row.Plan.RootPath); err != nil {
			return err
		}
	}
	return nil
}

// CheckMove refuses a move onto unsaved text. root is the folder on disk that
// the record's destination is relative to.
func (s *SourceMutationService) CheckMove(ctx context.Context, record sourceledger.RecordInput, root string) error {
	if s.Journal.db == nil || record.Op != api.SourceChangeOpRename {
		return nil
	}
	moving := record.FromPath
	if record.FromRootID != "" && record.FromRootID != record.RootID {
		moving = ""
	}
	paths, err := db.UnsavedTextAt(ctx, s.Journal.db, db.EditorPlace{
		ProjectID: record.ProjectID, BranchID: record.BranchID.String(), RootID: record.RootID, Path: record.Path, FoldsCase: confine.FoldsCase(root),
	}, moving)
	if err != nil || len(paths) == 0 {
		return err
	}
	return &UnsavedTextError{Path: paths[0], Others: len(paths) - 1}
}

// UnsettledOperation names an operation that moves, removes or restores the
// path, or a folder above it, and has not been recorded. Empty means none.
func (s *SourceMutationService) UnsettledOperation(ctx context.Context, projectID string, branch sourcebranch.ID, rootID, path string) (string, error) {
	rows, err := unsettledMoves(ctx, s.Journal.db, projectID)
	for _, row := range rows {
		if row.Plan.movesEntry(branch, rootID, path) {
			return row.ID, nil
		}
	}
	return "", err
}

// unsettledMoves lists the operations that move an entry and are not recorded,
// oldest first. A failed one counts while it holds the entry.
func unsettledMoves(ctx context.Context, database db.Handle, projectID string) ([]*sourceMutationRow, error) {
	if database == nil {
		return nil, nil
	}
	rows, err := database.QueryContext(ctx, `SELECT id, status, plan_json FROM source_mutations WHERE project_id=?
 AND (status IN (?,?) OR status=? AND COALESCE(json_extract(plan_json,'$.hold_started'),0)=1) ORDER BY rowid`,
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
		if err := json.Unmarshal([]byte(raw), &row.Plan); err != nil {
			return nil, fmt.Errorf("decode source mutation %s: %w", row.ID, err)
		}
		out = append(out, row)
	}
	return out, rows.Err()
}

// settleStoppedMoves records the moves that changed the disk and then stopped,
// so a further move starts from recorded places. An operation that still runs
// is left to finish. One that cannot be finished keeps only its own paths
// busy, through requireSettledPaths.
func (s *SourceMutationService) settleStoppedMoves(ctx context.Context, projectID string) error {
	rows, err := unsettledMoves(ctx, s.Journal.db, projectID)
	if err != nil || len(rows) == 0 {
		return err
	}
	memory, err := newSourceOperationMemory()
	if err != nil {
		return err
	}
	for _, row := range rows {
		if row.Status != SourceMutationFileApplied || !row.Plan.moves() || s.Paths.running(row.Plan) {
			continue
		}
		if err := s.recoverOne(ctx, row, memory); err != nil {
			slog.WarnContext(ctx, "finish an earlier file operation", "operation_id", row.ID, "err", err)
		}
	}
	return nil
}

// requireSettledPaths refuses an operation on paths that an earlier one still
// moves.
func requireSettledPaths(ctx context.Context, database db.Handle, operationID, projectID string, records []sourceledger.RecordInput) error {
	return requireSettledMove(ctx, database, &sourceMutationRow{ID: operationID, ProjectID: projectID}, records)
}

func requireSettledMove(ctx context.Context, database db.Handle, incoming *sourceMutationRow, records []sourceledger.RecordInput) error {
	rows, err := unsettledMoves(ctx, database, incoming.ProjectID)
	if err != nil {
		return err
	}
	for _, row := range rows {
		if row.ID == incoming.ID {
			continue
		}
		for _, in := range records {
			from := in.FromRootID
			if from == "" {
				from = in.RootID
			}
			if row.Plan.movesEntry(in.BranchID, in.RootID, in.Path) || in.FromPath != "" && row.Plan.movesEntry(in.BranchID, from, in.FromPath) {
				if incoming.Plan.Kind == sourcePlanRestore && row.Plan.Kind == sourcePlanRestore &&
					incoming.Plan.HistoryEntryID != "" && row.Plan.HistoryEntryID == incoming.Plan.HistoryEntryID {
					return ErrSourceHistoryChanged
				}
				return ErrSourceBusy
			}
		}
	}
	return nil
}

func (p *sourceMutationPlan) moves() bool {
	for _, in := range p.ledgerInputs("") {
		if in.Op == api.SourceChangeOpRename || in.Op == api.SourceChangeOpDelete {
			return true
		}
	}
	return p.Kind == sourcePlanRestore
}

// movesEntry reports whether the operation takes the path away from its place
// or brings it there.
func (p *sourceMutationPlan) movesEntry(branch sourcebranch.ID, rootID, path string) bool {
	within := func(b sourcebranch.ID, root, entry string) bool {
		return b == branch && root == rootID && entry != "" && (path == entry || strings.HasPrefix(path, entry+"/"))
	}
	for _, in := range p.ledgerInputs("") {
		switch {
		case in.Op == api.SourceChangeOpRename:
			from := in.FromRootID
			if from == "" {
				from = in.RootID
			}
			if within(in.BranchID, from, in.FromPath) || within(in.BranchID, in.RootID, in.Path) {
				return true
			}
		case in.Op == api.SourceChangeOpDelete || p.Kind == sourcePlanRestore:
			if within(in.BranchID, in.RootID, in.Path) || in.MovedTo != nil && within(in.MovedTo.BranchID, in.MovedTo.RootID, in.MovedTo.Path) {
				return true
			}
		}
	}
	return false
}

// arrivedAt turns the removal that ends a move into the announcement of it.
func arrivedAt(change sourcefeed.Change, to *sourceledger.MovedTo) sourcefeed.Change {
	if to == nil {
		return change
	}
	change.Op = api.SourceChangeOpRename
	change.FromRootID, change.FromPath, change.FromAbsPath = change.RootID, change.Path, change.AbsPath
	change.RootID, change.Path, change.AbsPath = to.RootID, to.Path, ""
	return change
}
