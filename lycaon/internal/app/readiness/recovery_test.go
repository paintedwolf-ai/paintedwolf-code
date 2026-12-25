package readiness

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/bootrecovery"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
)

// A query the schema refuses would leave every item of its kind without a name.
func TestEveryItemNameCanBeRead(t *testing.T) {
	database := testdbfixture.Open(t, "names.db")
	for _, kind := range []bootrecovery.ItemKind{
		bootrecovery.ItemApproval,
		bootrecovery.ItemChatPermission,
		bootrecovery.ItemChat,
		bootrecovery.ItemPrompt,
		bootrecovery.ItemHomeStart,
		bootrecovery.ItemProject,
		bootrecovery.ItemFileChange,
		bootrecovery.ItemDocument,
		bootrecovery.ItemRewind,
		bootrecovery.ItemWorker,
		bootrecovery.ItemWorkflow,
		bootrecovery.ItemWait,
		bootrecovery.ItemWatch,
		bootrecovery.ItemExtension,
	} {
		if _, ok := itemNames[kind]; !ok {
			t.Errorf("itemNames missing entry for %s", kind)
		}
	}
	for kind, source := range itemNames {
		var own, place, created string
		err := database.QueryRowContext(t.Context(), source.query, "none").Scan(&own, &place, &created)
		if !errors.Is(err, sql.ErrNoRows) {
			t.Errorf("%s: %v, want no rows", kind, err)
		}
	}
}

func TestUnsettledItemsAreNamedAsTheAppShowsThem(t *testing.T) {
	database := testdbfixture.Open(t, "names.db")
	for _, chat := range []string{"titled", "untitled", "damaged"} {
		testdbseed.InsertSession(t, database, chat, "project")
	}
	for _, change := range []string{
		`UPDATE sessions SET title = 'Plan the harvest' WHERE id = 'titled'`,
		`UPDATE sessions SET created_at = '2026-03-03T12:00:00.000000000Z' WHERE id = 'untitled'`,
		`UPDATE sessions SET created_at = 'damaged' WHERE id = 'damaged'`,
		`INSERT INTO rewind_operations(id, session_id, anchor_message_id, input_digest, project_dir, status, created_at, updated_at)
			VALUES ('rewind', 'titled', 'anchor', 'x', '', 'applying', '2026-03-03T12:00:00.000000000Z', '')`,
	} {
		_, err := database.ExecContext(t.Context(), change)
		testutil.FailErr(t, "seed", err)
	}
	registry := bootrecovery.New()
	for _, recovery := range []string{"session-turns", "transcripts"} {
		testutil.FailErr(t, "register", registry.Register(bootrecovery.Entry{
			Name: recovery, Kind: bootrecovery.KindReconcile, Phase: bootrecovery.PhaseServe,
			Run: func(ctx context.Context) error {
				var left bootrecovery.Items
				for _, chat := range []string{"titled", "untitled", "damaged"} {
					if err := left.Settled(ctx, bootrecovery.ItemChat, chat, errors.New("damaged")); err != nil {
						return err
					}
				}
				if err := left.Settled(ctx, bootrecovery.ItemRewind, "rewind", errors.New("damaged")); err != nil {
					return err
				}
				return left.Err()
			},
		}))
	}
	_, err := registry.Run(t.Context(), bootrecovery.PhaseServe)
	testutil.FailErr(t, "run", err)

	var names []string
	for _, item := range NewRecovery(registry, database).Unsettled(t.Context()).Items {
		names = append(names, item.Name)
	}
	want := []string{`chat "Plan the harvest"`, "chat from 3 March 2026", "chat damaged", `rewind in chat "Plan the harvest"`}
	if !slices.Equal(names, want) {
		t.Errorf("names = %q\nwant each item once: %q", names, want)
	}
}
