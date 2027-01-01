package sourceledger

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
)

// ErrUndoRewritten reports that an undo of the selected turns was taken back,
// which wrote their text anew, out of the reach of their inverses.
var ErrUndoRewritten = errors.New("selected text was written anew")

// RewindStep is one landed change of a file, named by its versions. Undone
// changes are the selected ones, those that an earlier undo took back, and that
// undo itself.
type RewindStep struct {
	Before, After string
	Undone        bool
}

type rewindStep struct {
	RewindStep
	effect, cause, batch, restores string
	authors                        []effectTurn
}

type effectTurn struct {
	Session string `json:"session"`
	Turn    int    `json:"turn"`
}

// RewindSteps lists file's changes in order, those that stay included, from the
// first one that this undo or an earlier undo among them took back. It returns
// ErrHistoryNotFound if the history does not show what an earlier undo took back.
func (s *History) RewindSteps(ctx context.Context, file RewindFile) ([]RewindStep, error) {
	steps, err := s.fileSteps(ctx, file)
	if err != nil {
		return nil, err
	}
	first := slices.IndexFunc(steps, func(step rewindStep) bool { return slices.Contains(file.undone, step.effect) })
	if first < 0 {
		return nil, ErrHistoryNotFound
	}
	for i := range steps {
		steps[i].Undone = slices.Contains(file.undone, steps[i].effect)
	}
	// Later undos come first: each can only take back what came before it.
	for i := len(steps) - 1; i >= first; i-- {
		switch steps[i].cause {
		case CauseSessionRewind:
			steps[i].Undone = true
			from, err := markTakenBack(file, steps, i)
			if err != nil {
				return nil, err
			}
			first = min(first, from)
		case CauseSessionRewindRollback:
			steps[i].Undone = true
			undo := slices.IndexFunc(steps[:i], func(step rewindStep) bool {
				return step.cause == CauseSessionRewind && step.batch == steps[i].batch
			})
			if undo < 0 {
				return nil, ErrHistoryNotFound
			}
			first = min(first, undo)
		}
	}
	out := make([]RewindStep, 0, len(steps)-first)
	for _, step := range steps[first:] {
		out = append(out, step.RewindStep)
	}
	return out, nil
}

// markTakenBack marks what the undo at took back, unless that undo was taken back
// itself: the changes of one chat's turns from the first one after the version
// that it restored. It returns the place of that change.
func markTakenBack(file RewindFile, steps []rewindStep, at int) (int, error) {
	undo := steps[at]
	first := -1
	for i, step := range steps[:at] {
		if step.Before == undo.restores && len(step.authors) > 0 {
			first = i
		}
	}
	if undo.restores == "" || first < 0 {
		return 0, ErrHistoryNotFound
	}
	from := steps[first].authors[0]
	for _, author := range steps[first].authors {
		if author.Session != from.Session {
			return 0, ErrHistoryNotFound
		}
		from.Turn = min(from.Turn, author.Turn)
	}
	rolledBack := slices.ContainsFunc(steps[at:], func(step rewindStep) bool {
		return step.cause == CauseSessionRewindRollback && step.batch == undo.batch
	})
	for i := first; i < at; i++ {
		taken := slices.ContainsFunc(steps[i].authors, func(author effectTurn) bool {
			return author.Session == from.Session && author.Turn >= from.Turn
		})
		if taken && rolledBack && slices.Contains(file.undone, steps[i].effect) {
			return 0, ErrUndoRewritten
		}
		steps[i].Undone = steps[i].Undone || taken && !rolledBack
	}
	return first, nil
}

func (s *History) fileSteps(ctx context.Context, file RewindFile) ([]rewindStep, error) {
	rows, err := s.sqlDB.QueryContext(ctx, `SELECT e.id,COALESCE(e.before_version_id,''),e.after_version_id,o.cause,o.batch_id,COALESCE(v.derived_from_version_id,''),
      (SELECT json_group_array(json_object('session',a.session_id,'turn',a.turn)) FROM source_effect_authors a WHERE a.effect_id=e.id AND a.origin='agent')
    FROM source_effects e JOIN source_operations o ON o.id=e.operation_id
    JOIN source_versions v ON v.id=e.after_version_id
    WHERE e.project_id=? AND e.file_id=? AND o.branch_id=? AND v.landing=? ORDER BY e.ordinal`,
		file.Expected.ProjectID, file.FileID, file.BranchID.String(), LandingWorkingFile)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var steps []rewindStep
	for rows.Next() {
		var step rewindStep
		var authors string
		if err := rows.Scan(&step.effect, &step.Before, &step.After, &step.cause, &step.batch, &step.restores, &authors); err != nil {
			return nil, err
		}
		if err := json.Unmarshal([]byte(authors), &step.authors); err != nil {
			return nil, err
		}
		steps = append(steps, step)
	}
	return steps, rows.Err()
}
