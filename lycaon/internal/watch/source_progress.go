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

const observationPrefix = "source:generation:"

func observationKey(index int) string { return observationPrefix + strconv.Itoa(index) }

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

// The caller holds the registration writer transaction. A stale sample cannot
// consume an occurrence or rewind a selector after another observer advanced it.
func acceptsObservation(reg Registration, updates map[string]string) bool {
	for key, value := range updates {
		if strings.HasPrefix(key, observationPrefix) && (value == "" || nextObservation(reg.Cursors[key]) != value) {
			return false
		}
	}
	return true
}

type sourceSample struct {
	reg   Registration
	index int
}

func beginSample(reg Registration, index int) sourceSample {
	reg.Cursors = maps.Clone(reg.Cursors)
	return sourceSample{reg: reg, index: index}
}

func (sample *sourceSample) commit(ctx context.Context, s *Store, input *MatchInput, updates map[string]string) (bool, error) {
	key := observationKey(sample.index)
	next := nextObservation(sample.reg.Cursors[key])
	if next == "" {
		return false, fmt.Errorf("invalid source generation for alternative %d", sample.index)
	}
	updates[key] = next
	var changed bool
	var err error
	if input == nil {
		changed, err = sample.advance(ctx, s, updates)
	} else {
		if input.OccurrenceID == "" {
			input.OccurrenceID = input.SourceKind + ":" + next
		}
		input.Alternative = sample.index
		changed, err = emitSourceWatchMatch(s, ctx, sample.reg, *input, updates)
	}
	if changed && err == nil {
		maps.Copy(sample.reg.Cursors, updates)
	}
	return changed, err
}

func (sample *sourceSample) advance(ctx context.Context, s *Store, updates map[string]string) (bool, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback() }()
	current, err := loadRegistrationByIDTx(ctx, tx, sample.reg.WatchID)
	if err != nil {
		return false, err
	}
	if !acceptsObservation(current, updates) || !current.Lifecycle.State.IsWatching() {
		return false, nil
	}
	if err := storeCursorsTx(ctx, tx, current, updates, s.clock.Now()); err != nil {
		return false, err
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	return true, nil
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
