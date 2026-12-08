package watch

import (
	"errors"
	"strings"
	"testing"
	"time"

	awaitstore "github.com/lycaon/lycaon/internal/await"
	"github.com/lycaon/lycaon/internal/db"
)

// The folded-name read inside the write returns NameTakenError for every
// spelling of a held name; a refusal from the unique index itself maps to the
// generic store conflict, never to a name decision.
func TestStandingNameConflictsAreTyped(t *testing.T) {
	h := newWW07StandingHarness(t, time.Date(2026, 11, 24, 14, 0, 0, 0, time.UTC))
	ctx := t.Context()
	create := func(name string) (StandingWatch, error) {
		return h.engine.Create(ctx, h.ownerID, StandingWatchInput{
			ProjectID: h.projectID, Name: name, Prompt: "check",
			Conditions: []awaitstore.Condition{{Kind: "timer", EveryMinutes: 30}},
		})
	}
	held, err := create("Nightly build")
	if err != nil {
		t.Fatalf("create held name: %v", err)
	}
	other, err := create("Other watch")
	if err != nil {
		t.Fatalf("create other name: %v", err)
	}
	for _, spelling := range []string{held.Name, strings.ToUpper(held.Name), strings.ToLower(held.Name)} {
		var nameErr *NameTakenError
		if _, err := create(spelling); !errors.As(err, &nameErr) {
			t.Fatalf("create %q: %v, want NameTakenError", spelling, err)
		}
	}

	_, indexErr := h.db.ExecContext(ctx, `UPDATE standing_watch_settings SET name_folded = ? WHERE watch_id = ?`,
		foldStandingName(held.Name), other.WatchID)
	err = db.UniqueConflict(indexErr)
	var nameErr *NameTakenError
	if !errors.Is(err, db.ErrUniqueConflict) || errors.As(err, &nameErr) {
		t.Fatalf("index refusal mapped to %v, want db.ErrUniqueConflict", err)
	}
}
