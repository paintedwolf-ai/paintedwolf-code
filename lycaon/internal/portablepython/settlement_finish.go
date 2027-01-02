package portablepython

import (
	"context"
	"errors"
	"log/slog"
	"slices"

	"github.com/lycaon/lycaon/internal/bootrecovery"
	"github.com/lycaon/lycaon/internal/howl/workspace"
	"github.com/lycaon/lycaon/internal/pythondocuments"
)

var _ workspace.Decisions = (*SettlementStore)(nil)

// Waiting implements workspace.Decisions.
func (s *SettlementStore) Waiting(ctx context.Context, image string) (bool, error) {
	records, damaged, err := s.decided(ctx)
	if err != nil {
		return false, err
	}
	if len(damaged) > 0 {
		return true, nil
	}
	return slices.ContainsFunc(records, func(record SettlementRecord) bool {
		return record.waits(func(root RecordedRoot) bool { return root.Image.Image == image })
	}), nil
}

func (r SettlementRecord) waits(selected func(RecordedRoot) bool) bool {
	return slices.ContainsFunc(r.Roots, func(root RecordedRoot) bool { return root.Outcome == DatabaseDecided && selected(root) })
}

// Finish implements workspace.Decisions. A program that is still making its
// changes is waited for.
func (s *SettlementStore) Finish(ctx context.Context, sessionID, key string, databases workspace.Placer) error {
	records, damaged, err := s.decided(ctx)
	if err != nil {
		return err
	}
	var damagedErr error
	for _, bad := range damaged {
		if sessionID == "" || bad.sessionID == sessionID {
			damagedErr = errors.Join(damagedErr, bad.err)
		}
	}
	if damagedErr != nil {
		return damagedErr
	}
	selected := func(root RecordedRoot) bool { return root.Image.RootID == key }
	for _, found := range records {
		if !found.waits(selected) {
			continue
		}
		if err := s.work(ctx, found.ExecutionID, func(record *SettlementRecord) error {
			work := settlementWork{store: s, place: databases.PlaceDecided}
			failed := work.placeRoots(ctx, record, selected)
			steps, err := s.steps(ctx, record.ExecutionID)
			if err != nil {
				return err
			}
			if err := work.end(ctx, record, steps, nil); err != nil {
				return err
			}
			dropPlaced(databases, record)
			return failed
		}); err != nil {
			return err
		}
	}
	return nil
}

func dropPlaced(databases workspace.Placer, record *SettlementRecord) {
	for _, root := range record.Roots {
		if root.Outcome != DatabaseDecided {
			// A copy that stays is removed when the directory opens next.
			_ = databases.DropImage(root.Image)
		}
	}
}

// ErrSettlementPlaceGone reports that the session or project folder a decided
// file change belonged to no longer exists, so no later attempt can finish it.
var ErrSettlementPlaceGone = errors.New("settlement destination no longer exists")

// SettlementPlaces finds where the changes of a stopped program belong.
type SettlementPlaces struct {
	Databases func(ctx context.Context, record SettlementRecord) (workspace.Placer, error)
	Files     func(ctx context.Context, record SettlementRecord) (pythondocuments.DocumentStore, error)
}

// SetPlaces must be called before the first Resume.
func (s *SettlementStore) SetPlaces(places SettlementPlaces) {
	if s != nil {
		s.places.Store(&places)
	}
}

// Resume finishes the changes that a stopped or failed call left, for one
// session or, without a name, for all. A database that cannot be placed yet
// stays decided. A file whose folder is gone ends as not changed, because
// nothing would ever finish it.
func (s *SettlementStore) Resume(ctx context.Context, sessionID string) error {
	if s == nil {
		return nil
	}
	places := s.places.Load()
	if places == nil {
		return nil
	}
	records, damaged, err := s.decided(ctx)
	if err != nil {
		return err
	}
	changes := bootrecovery.Items{Kind: "Python change"}
	for _, bad := range damaged {
		if sessionID == "" || bad.sessionID == sessionID {
			changes.Fail(bad.executionID, bad.err)
		}
	}
	for _, found := range records {
		if sessionID != "" && found.Scope.SessionID != sessionID {
			continue
		}
		if err := changes.Settle(ctx, found.ExecutionID, func(ctx context.Context) error {
			return s.work(ctx, found.ExecutionID, func(record *SettlementRecord) error { return s.resume(ctx, record, *places) })
		}); err != nil {
			return errors.Join(changes.Err(), err)
		}
	}
	return changes.Err()
}

func (s *SettlementStore) resume(ctx context.Context, record *SettlementRecord, places SettlementPlaces) error {
	work := settlementWork{store: s}
	var databases workspace.Placer
	if record.waits(func(RecordedRoot) bool { return true }) {
		var err error
		if databases, err = places.Databases(ctx, *record); err != nil {
			slog.WarnContext(ctx, "a saved Python change waits for its databases", "execution_id", record.ExecutionID, "error", err)
			databases = nil
		} else {
			work.place = databases.PlaceDecided
		}
	}
	steps, err := s.steps(ctx, record.ExecutionID)
	if err != nil {
		return err
	}
	if openSteps(steps) {
		if work.documents, err = places.Files(ctx, *record); err != nil {
			slog.WarnContext(ctx, "the files of a saved Python change cannot be reached", "execution_id", record.ExecutionID, "error", err)
			if errors.Is(err, ErrSettlementPlaceGone) {
				if err := work.giveUp(ctx, record.ExecutionID, steps); err != nil {
					return err
				}
			} else {
				work.documents = nil
			}
		}
	}
	if err := work.finish(ctx, record, steps); err != nil {
		return err
	}
	if databases != nil {
		dropPlaced(databases, record)
	}
	return nil
}
