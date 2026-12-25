package sourceledger

import (
	"context"

	"github.com/lycaon/lycaon/pkg/api"
)

// maxRewindHistoryBytes bounds the file states one undo reads.
const maxRewindHistoryBytes = 64 << 20

// RewindStep is one landed change of a file, from the first undone one on.
type RewindStep struct {
	Undone        bool
	Before, After RestorableVersion
	// Restores is the version an earlier undo went back to, and RollsBack says
	// that the change took such an undo back.
	Restores  string
	RollsBack bool
}

// VisitRewindHistory visits file's changes in order, those that stay included.
// It returns ErrVersionUnavailable if one of them can no longer be read.
func (s *History) VisitRewindHistory(ctx context.Context, file RewindFile, visit func(RewindStep) error) error {
	if len(file.undone) == 0 {
		return ErrVersionUnavailable
	}
	undone := make(map[string]bool, len(file.undone))
	for _, id := range file.undone {
		undone[id] = true
	}
	type row struct {
		effect, before, after, restores string
		rollsBack                       bool
	}
	var steps []row
	rows, err := s.sqlDB.QueryContext(ctx, `SELECT e.id,COALESCE(e.before_version_id,''),e.after_version_id,
      CASE WHEN o.cause=? THEN COALESCE(v.derived_from_version_id,'') ELSE '' END, o.cause=?
    FROM source_effects e JOIN source_operations o ON o.id=e.operation_id
    JOIN source_versions v ON v.id=e.after_version_id
    WHERE e.project_id=? AND e.file_id=? AND o.branch_id=? AND v.landing=?
      AND e.ordinal>=(SELECT ordinal FROM source_effects WHERE id=?)
    ORDER BY e.ordinal LIMIT 10001`, CauseSessionRewind, CauseSessionRewindRollback,
		file.Expected.ProjectID, file.FileID, file.BranchID.String(), LandingWorkingFile, file.undone[0])
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var step row
		if err := rows.Scan(&step.effect, &step.before, &step.after, &step.restores, &step.rollsBack); err != nil {
			return err
		}
		steps = append(steps, step)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if len(steps) > 10000 {
		return ErrVersionUnavailable
	}
	var last RestorableVersion
	retained := 0
	read := func(id string) (RestorableVersion, error) {
		if id != "" && id == last.ID {
			return last, nil
		}
		version, err := s.ReadRestorableVersion(ctx, file.Expected.ProjectID, id)
		if err != nil {
			return RestorableVersion{}, err
		}
		if retained += len(version.Content); version.State != api.SourceVersionStateContent || retained > maxRewindHistoryBytes {
			return RestorableVersion{}, ErrVersionUnavailable
		}
		return version, nil
	}
	for _, step := range steps {
		if step.before == "" {
			return ErrVersionUnavailable
		}
		before, err := read(step.before)
		if err != nil {
			return err
		}
		if last, err = read(step.after); err != nil {
			return err
		}
		if err := visit(RewindStep{Undone: undone[step.effect], Before: before, After: last, Restores: step.restores, RollsBack: step.rollsBack}); err != nil {
			return err
		}
	}
	return nil
}
