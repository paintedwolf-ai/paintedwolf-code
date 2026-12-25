package sourceledger

import (
	"context"
	"slices"
)

// RewindStep is one landed change of a file, named by its versions.
type RewindStep struct {
	Ordinal       int64
	Undone        bool
	Before, After string
	// Restores is the version that an earlier undo, or the taking back of one,
	// went back to. RollsBack tells the latter.
	Restores  string
	RollsBack bool
}

// RewindSteps lists file's changes after ordinal in order, from the first undone
// one on, those that stay included.
func (s *History) RewindSteps(ctx context.Context, file RewindFile, ordinal int64) ([]RewindStep, error) {
	if len(file.undone) == 0 {
		return nil, ErrVersionUnavailable
	}
	rows, err := s.sqlDB.QueryContext(ctx, `SELECT e.ordinal,e.id,COALESCE(e.before_version_id,''),e.after_version_id,
      CASE WHEN o.cause IN (?,?) THEN COALESCE(v.derived_from_version_id,'') ELSE '' END, o.cause=?
    FROM source_effects e JOIN source_operations o ON o.id=e.operation_id
    JOIN source_versions v ON v.id=e.after_version_id
    WHERE e.project_id=? AND e.file_id=? AND o.branch_id=? AND v.landing=?
      AND e.ordinal>? AND e.ordinal>=(SELECT ordinal FROM source_effects WHERE id=?)
    ORDER BY e.ordinal`, CauseSessionRewind, CauseSessionRewindRollback, CauseSessionRewindRollback,
		file.Expected.ProjectID, file.FileID, file.BranchID.String(), LandingWorkingFile, ordinal, file.undone[0])
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var steps []RewindStep
	for rows.Next() {
		var step RewindStep
		var effect string
		if err := rows.Scan(&step.Ordinal, &effect, &step.Before, &step.After, &step.Restores, &step.RollsBack); err != nil {
			return nil, err
		}
		step.Undone = slices.Contains(file.undone, effect)
		steps = append(steps, step)
	}
	return steps, rows.Err()
}
