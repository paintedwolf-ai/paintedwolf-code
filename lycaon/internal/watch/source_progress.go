package watch

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"maps"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
)

func observationKey(index int) string { return "source:generation:" + strconv.Itoa(index) }

// Each new selector gets a fresh identity, even if an edit reuses the array slot.
func seedObservation(cursors map[string]string, index int) {
	cursors[observationKey(index)] = uuid.NewString() + ":0"
}

func nextObservation(token string) string {
	id, generation, ok := strings.Cut(token, ":")
	n, err := strconv.ParseUint(generation, 10, 64)
	if !ok || err != nil || id == "" || n == ^uint64(0) {
		return ""
	}
	return id + ":" + strconv.FormatUint(n+1, 10)
}

type sourceSample struct {
	reg   Registration
	index int
}

func beginSample(reg Registration, index int) sourceSample {
	reg.Cursors = maps.Clone(reg.Cursors)
	return sourceSample{reg: reg, index: index}
}

// claimTx counts the sample's generation up if the stored watch still has it.
// A stale sample can neither consume an occurrence nor rewind a selector after
// another observer advanced it.
func (sample *sourceSample) claimTx(ctx context.Context, tx *sql.Tx, now time.Time) (bool, error) {
	generation := sample.reg.Cursors[observationKey(sample.index)]
	next := nextObservation(generation)
	if next == "" {
		return false, fmt.Errorf("invalid source generation for alternative %d", sample.index)
	}
	field := `$."` + observationKey(sample.index) + `"`
	result, err := tx.ExecContext(ctx, "UPDATE watch_registrations SET cursors_json=json_set(cursors_json,?,?), updated_at=? WHERE watch_id=? AND json_extract(cursors_json,?)=?",
		field, next, now.UTC().Format(time.RFC3339Nano), sample.reg.WatchID, field, generation)
	if err != nil {
		return false, err
	}
	claimed, err := result.RowsAffected()
	return claimed == 1, err
}

func (sample *sourceSample) commit(ctx context.Context, s *Store, input *MatchInput, updates map[string]string) (bool, error) {
	if input == nil {
		return sample.advance(ctx, s, updates)
	}
	if input.OccurrenceID == "" {
		input.OccurrenceID = input.SourceKind + ":" + nextObservation(sample.reg.Cursors[observationKey(sample.index)])
	}
	input.Alternative = sample.index
	record := sample.record
	if sample.reg.Owner.Kind == OwnerPerson {
		record = sample.recordStanding
	}
	changed, err := record(ctx, s, *input, updates)
	if changed && err == nil {
		sample.advanced(updates)
	}
	return changed, err
}

func (sample *sourceSample) record(ctx context.Context, s *Store, input MatchInput, updates map[string]string) (bool, error) {
	watch, err := checkWatch(ctx, s, sample.reg.WatchID)
	if err != nil {
		return false, err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback() }()
	now := s.clock.Now()
	stored, err := loadRegistrationByIDTx(ctx, tx, sample.reg.WatchID)
	if err != nil {
		return false, err
	}
	if expiredAgent(stored, now) {
		return false, commitExpiry(ctx, s, tx, stored, now)
	}
	if claimed, err := sample.claimTx(ctx, tx, now); err != nil || !claimed {
		return false, err
	}
	_, recorded, err := commitMatch(ctx, s, tx, watch, observation{match: &input, cursors: updates, generation: input.ParentGenerationGuard}, nil, now)
	return recorded, err
}

func (sample *sourceSample) advance(ctx context.Context, s *Store, updates map[string]string) (bool, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback() }()
	now := s.clock.Now()
	if claimed, err := sample.claimTx(ctx, tx, now); err != nil || !claimed {
		return false, err
	}
	stored, err := loadRegistrationByIDTx(ctx, tx, sample.reg.WatchID)
	if err != nil {
		return false, err
	}
	if !stored.Lifecycle.State.IsWatching() {
		return false, nil
	}
	if err := storeCursorsTx(ctx, tx, stored, updates, now); err != nil {
		return false, err
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	sample.advanced(updates)
	return true, nil
}

// advanced makes the sample what the transaction it committed has stored.
func (sample *sourceSample) advanced(updates map[string]string) {
	key := observationKey(sample.index)
	sample.reg.Cursors[key] = nextObservation(sample.reg.Cursors[key])
	maps.Copy(sample.reg.Cursors, updates)
}

// commitCursors ends the transaction of a fact that matched nothing.
func commitCursors(ctx context.Context, tx *sql.Tx, reg Registration, seen observation, now time.Time) error {
	if len(seen.cursors) == 0 || reg.Lifecycle.State != StateLive {
		return nil
	}
	if err := verifyWatchParentGenerationTx(ctx, tx, seen.generation); err != nil {
		return err
	}
	if err := storeCursorsTx(ctx, tx, reg, seen.cursors, now); err != nil {
		return err
	}
	return tx.Commit()
}

func storeCursorsTx(ctx context.Context, tx *sql.Tx, reg Registration, updates map[string]string, now time.Time) error {
	maps.Copy(reg.Cursors, updates)
	raw, err := json.Marshal(reg.Cursors)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, "UPDATE watch_registrations SET cursors_json=?, updated_at=? WHERE watch_id=?", string(raw), now.UTC().Format(time.RFC3339Nano), reg.WatchID)
	return err
}
