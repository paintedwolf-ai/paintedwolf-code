package project_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/eventoutbox"
	"github.com/lycaon/lycaon/internal/events"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

type countingProjectOutbox struct {
	inner         *eventoutbox.Outbox
	fail          error
	notifications int
}

func (o *countingProjectOutbox) EnqueueProjectTx(ctx context.Context, tx *sql.Tx, projectID string, event any) error {
	if o.fail != nil {
		return o.fail
	}
	return o.inner.EnqueueProjectTx(ctx, tx, projectID, event)
}

func (o *countingProjectOutbox) Notify() {
	o.notifications++
	if o.inner != nil {
		o.inner.Notify()
	}
}

func countProjectOutboxEvents(t *testing.T, sqlDB *db.Store, projectID string) int {
	t.Helper()
	var count int
	testutil.FailErr(t, "count project outbox events", sqlDB.QueryRowContext(
		t.Context(),
		`SELECT COUNT(*) FROM event_outbox WHERE project_id = ? AND topic = 'project'`,
		projectID,
	).Scan(&count))
	return count
}

func latestProjectOutboxPayload(t *testing.T, sqlDB *db.Store, projectID string) string {
	t.Helper()
	var raw string
	testutil.FailErr(t, "read latest project outbox event", sqlDB.QueryRowContext(
		t.Context(),
		`SELECT data_json FROM event_outbox WHERE project_id = ? AND topic = 'project' ORDER BY id DESC LIMIT 1`,
		projectID,
	).Scan(&raw))
	return raw
}

func assertDecodedEventExcludesPrivateIdentity(t *testing.T, raw, privateIdentity string) api.ProjectEvent {
	t.Helper()
	var decoded any
	testutil.FailErr(t, "decode raw outbox JSON", json.Unmarshal([]byte(raw), &decoded))
	var walk func(path string, v any)
	walk = func(path string, v any) {
		switch x := v.(type) {
		case map[string]any:
			for k, val := range x {
				if strings.EqualFold(k, "draft_identity") || strings.Contains(strings.ToLower(k), "draft_identity") {
					t.Fatalf("public outbox JSON exposed private key %s.%s", path, k)
				}
				walk(path+"."+k, val)
			}
		case []any:
			for _, elem := range x {
				walk(path+"[]", elem)
			}
		case string:
			if strings.Contains(x, privateIdentity) {
				t.Fatalf("public outbox JSON value at %s leaked private identity %q: %q", path, privateIdentity, x)
			}
		}
	}
	walk("$", decoded)

	var ev api.ProjectEvent
	testutil.FailErr(t, "decode project event", json.Unmarshal([]byte(raw), &ev))
	if ev.Action != api.ProjectEventUpdated || ev.Project == nil || ev.Project.Promotion == nil {
		t.Fatalf("unexpected decoded project event: %#v", ev)
	}
	if ev.Project.Promotion.Phase != string(project.PromotionCommitted) {
		t.Fatalf("decoded promotion phase = %q want %q", ev.Project.Promotion.Phase, project.PromotionCommitted)
	}
	if strings.Contains(ev.Project.Promotion.LastError, privateIdentity) ||
		strings.Contains(ev.Project.Promotion.DestinationPath, privateIdentity) ||
		strings.Contains(ev.Project.Promotion.RecoveryCode, privateIdentity) {
		t.Fatalf("decoded public promotion fields leaked private identity: %#v", ev.Project.Promotion)
	}
	return ev
}

func setupPromotionOutboxFixture(t *testing.T, commit bool) (string, *db.Store, *project.SQLRegistry, *countingProjectOutbox, string) {
	t.Helper()
	t.Setenv("LYCAON_CONFIG_DIR", t.TempDir())
	ctx := t.Context()
	dbPath := filepath.Join(t.TempDir(), "promotion-outbox.db")
	sqlDB := testdbfixture.OpenPath(t, dbPath)
	reg := project.NewSQLRegistry(sqlDB)
	outbox := &countingProjectOutbox{inner: eventoutbox.New(sqlDB, events.NewMemoryHub())}
	reg.SetEventOutbox(outbox)

	p, err := reg.Create(ctx, project.CreateParams{Draft: true})
	testutil.FailErr(t, "create draft project", err)
	dest := t.TempDir()
	_, err = project.NewPromotionEngine(reg, nil).Create(ctx, p.ID, dest, false)
	testutil.FailErr(t, "create promotion", err)
	if commit {
		_, err = reg.AdvancePromotion(ctx, p.ID, project.PromotionQueued, project.PromotionStaged, "src-sha", "man-sha", "", "")
		testutil.FailErr(t, "advance to staged", err)
		_, err = reg.AdvancePromotion(ctx, p.ID, project.PromotionStaged, project.PromotionInstalled, "src-sha", "man-sha", "", "")
		testutil.FailErr(t, "advance to installed", err)
		_, err = reg.CommitPromotion(ctx, p.ID)
		testutil.FailErr(t, "commit promotion", err)
	}
	return dbPath, sqlDB, reg, outbox, p.ID
}

func TestPromotionCleanupMutatorsAnnounceCommittedEventsWithoutPrivateIdentity(t *testing.T) {
	ctx := t.Context()
	dbPath, sqlDB, reg, outbox, projectID := setupPromotionOutboxFixture(t, true)
	const privateIdentity = "dev=42&ino=9001<private>"

	beforeEvents := countProjectOutboxEvents(t, sqlDB, projectID)
	beforeNotifies := outbox.notifications

	testutil.FailErr(t, "record draft identity", reg.RecordPromotionDraftIdentity(ctx, projectID, privateIdentity))
	if got := countProjectOutboxEvents(t, sqlDB, projectID); got != beforeEvents+1 {
		t.Fatalf("outbox events after RecordPromotionDraftIdentity = %d want %d", got, beforeEvents+1)
	}
	if outbox.notifications != beforeNotifies+1 {
		t.Fatalf("notifications after RecordPromotionDraftIdentity = %d want %d", outbox.notifications, beforeNotifies+1)
	}
	assertDecodedEventExcludesPrivateIdentity(t, latestProjectOutboxPayload(t, sqlDB, projectID), privateIdentity)

	testutil.FailErr(t, "mark draft moved", reg.MarkPromotionDraftMoved(ctx, projectID))
	if got := countProjectOutboxEvents(t, sqlDB, projectID); got != beforeEvents+2 {
		t.Fatalf("outbox events after MarkPromotionDraftMoved = %d want %d", got, beforeEvents+2)
	}
	if outbox.notifications != beforeNotifies+2 {
		t.Fatalf("notifications after MarkPromotionDraftMoved = %d want %d", outbox.notifications, beforeNotifies+2)
	}
	assertDecodedEventExcludesPrivateIdentity(t, latestProjectOutboxPayload(t, sqlDB, projectID), privateIdentity)

	// Verify durable state survives close and reopen through testdbfixture.OpenPath.
	testutil.FailErr(t, "close store", sqlDB.Close())
	reopenedDB := testdbfixture.OpenPath(t, dbPath)
	reopened := project.NewSQLRegistry(reopenedDB)
	got, err := reopened.GetPromotion(ctx, projectID)
	testutil.FailErr(t, "read promotion after reopen", err)
	if got == nil || got.DraftIdentity != privateIdentity || !got.DraftMoved {
		t.Fatalf("reopened promotion = %#v want identity=%q moved=true", got, privateIdentity)
	}
}

func TestPromotionCleanupMutatorsRejectInvalidTransitionsWithoutEvents(t *testing.T) {
	ctx := t.Context()

	t.Run("queued phase rejected", func(t *testing.T) {
		_, sqlDB, reg, outbox, projectID := setupPromotionOutboxFixture(t, false)
		beforeEvents := countProjectOutboxEvents(t, sqlDB, projectID)
		beforeNotifies := outbox.notifications

		if err := reg.RecordPromotionDraftIdentity(ctx, projectID, "id-1"); !errors.Is(err, project.ErrPromotionPhase) {
			t.Fatalf("RecordPromotionDraftIdentity err = %v want ErrPromotionPhase", err)
		}
		if err := reg.MarkPromotionDraftMoved(ctx, projectID); !errors.Is(err, project.ErrPromotionPhase) {
			t.Fatalf("MarkPromotionDraftMoved err = %v want ErrPromotionPhase", err)
		}
		if got := countProjectOutboxEvents(t, sqlDB, projectID); got != beforeEvents {
			t.Fatalf("outbox events after rejected transitions = %d want %d", got, beforeEvents)
		}
		if outbox.notifications != beforeNotifies {
			t.Fatalf("notifications after rejected transitions = %d want %d", outbox.notifications, beforeNotifies)
		}
		got, err := reg.GetPromotion(ctx, projectID)
		testutil.FailErr(t, "read promotion", err)
		if got.DraftIdentity != "" || got.DraftMoved {
			t.Fatalf("promotion mutated on rejected transitions: %#v", got)
		}
	})

	t.Run("blank draft identity rejected", func(t *testing.T) {
		_, sqlDB, reg, outbox, projectID := setupPromotionOutboxFixture(t, true)
		beforeEvents := countProjectOutboxEvents(t, sqlDB, projectID)
		beforeNotifies := outbox.notifications

		for _, blank := range []string{"", "   \t\n"} {
			if err := reg.RecordPromotionDraftIdentity(ctx, projectID, blank); !errors.Is(err, project.ErrPromotionPhase) {
				t.Fatalf("RecordPromotionDraftIdentity(%q) err = %v want ErrPromotionPhase", blank, err)
			}
		}
		if got := countProjectOutboxEvents(t, sqlDB, projectID); got != beforeEvents {
			t.Fatalf("outbox events after blank identity = %d want %d", got, beforeEvents)
		}
		if outbox.notifications != beforeNotifies {
			t.Fatalf("notifications after blank identity = %d want %d", outbox.notifications, beforeNotifies)
		}
		got, err := reg.GetPromotion(ctx, projectID)
		testutil.FailErr(t, "read promotion", err)
		if got.DraftIdentity != "" || got.DraftMoved {
			t.Fatalf("promotion mutated on blank identity: %#v", got)
		}
	})

	t.Run("move without recorded identity rejected", func(t *testing.T) {
		_, sqlDB, reg, outbox, projectID := setupPromotionOutboxFixture(t, true)
		beforeEvents := countProjectOutboxEvents(t, sqlDB, projectID)
		beforeNotifies := outbox.notifications

		if err := reg.MarkPromotionDraftMoved(ctx, projectID); !errors.Is(err, project.ErrPromotionPhase) {
			t.Fatalf("MarkPromotionDraftMoved without identity err = %v want ErrPromotionPhase", err)
		}
		if got := countProjectOutboxEvents(t, sqlDB, projectID); got != beforeEvents {
			t.Fatalf("outbox events after missing-identity move = %d want %d", got, beforeEvents)
		}
		if outbox.notifications != beforeNotifies {
			t.Fatalf("notifications after missing-identity move = %d want %d", outbox.notifications, beforeNotifies)
		}
		got, err := reg.GetPromotion(ctx, projectID)
		testutil.FailErr(t, "read promotion", err)
		if got.DraftIdentity != "" || got.DraftMoved {
			t.Fatalf("promotion mutated on missing-identity move: %#v", got)
		}
	})

	t.Run("duplicate identity and duplicate move rejected", func(t *testing.T) {
		_, sqlDB, reg, outbox, projectID := setupPromotionOutboxFixture(t, true)
		testutil.FailErr(t, "first record draft identity", reg.RecordPromotionDraftIdentity(ctx, projectID, "id-first"))
		beforeEvents := countProjectOutboxEvents(t, sqlDB, projectID)
		beforeNotifies := outbox.notifications

		if err := reg.RecordPromotionDraftIdentity(ctx, projectID, "id-second"); !errors.Is(err, project.ErrPromotionPhase) {
			t.Fatalf("second RecordPromotionDraftIdentity err = %v want ErrPromotionPhase", err)
		}
		if got := countProjectOutboxEvents(t, sqlDB, projectID); got != beforeEvents {
			t.Fatalf("outbox events after duplicate identity = %d want %d", got, beforeEvents)
		}
		if outbox.notifications != beforeNotifies {
			t.Fatalf("notifications after duplicate identity = %d want %d", outbox.notifications, beforeNotifies)
		}

		testutil.FailErr(t, "first mark draft moved", reg.MarkPromotionDraftMoved(ctx, projectID))
		beforeEvents = countProjectOutboxEvents(t, sqlDB, projectID)
		beforeNotifies = outbox.notifications

		if err := reg.MarkPromotionDraftMoved(ctx, projectID); !errors.Is(err, project.ErrPromotionPhase) {
			t.Fatalf("second MarkPromotionDraftMoved err = %v want ErrPromotionPhase", err)
		}
		if err := reg.RecordPromotionDraftIdentity(ctx, projectID, "id-after-move"); !errors.Is(err, project.ErrPromotionPhase) {
			t.Fatalf("RecordPromotionDraftIdentity after move err = %v want ErrPromotionPhase", err)
		}
		if got := countProjectOutboxEvents(t, sqlDB, projectID); got != beforeEvents {
			t.Fatalf("outbox events after duplicate move = %d want %d", got, beforeEvents)
		}
		if outbox.notifications != beforeNotifies {
			t.Fatalf("notifications after duplicate move = %d want %d", outbox.notifications, beforeNotifies)
		}
		got, err := reg.GetPromotion(ctx, projectID)
		testutil.FailErr(t, "read promotion", err)
		if got.DraftIdentity != "id-first" || !got.DraftMoved {
			t.Fatalf("promotion state corrupted: %#v", got)
		}
	})
}

func TestPromotionCleanupMutatorsRollBackOnOutboxFailure(t *testing.T) {
	ctx := t.Context()
	errInjected := errors.New("injected outbox enqueue failure")

	t.Run("record draft identity rolls back", func(t *testing.T) {
		dbPath, sqlDB, reg, outbox, projectID := setupPromotionOutboxFixture(t, true)
		beforeEvents := countProjectOutboxEvents(t, sqlDB, projectID)
		beforeNotifies := outbox.notifications
		outbox.fail = errInjected

		err := reg.RecordPromotionDraftIdentity(ctx, projectID, "id-rolled-back")
		if !errors.Is(err, errInjected) {
			t.Fatalf("RecordPromotionDraftIdentity err = %v want injected %v", err, errInjected)
		}
		if got := countProjectOutboxEvents(t, sqlDB, projectID); got != beforeEvents {
			t.Fatalf("outbox events after identity rollback = %d want %d", got, beforeEvents)
		}
		if outbox.notifications != beforeNotifies {
			t.Fatalf("notifications after identity rollback = %d want %d", outbox.notifications, beforeNotifies)
		}

		testutil.FailErr(t, "close store", sqlDB.Close())
		reopenedDB := testdbfixture.OpenPath(t, dbPath)
		got, err := project.NewSQLRegistry(reopenedDB).GetPromotion(ctx, projectID)
		testutil.FailErr(t, "read promotion after reopen", err)
		if got == nil || got.DraftIdentity != "" || got.DraftMoved {
			t.Fatalf("rolled-back identity persisted state: %#v", got)
		}
	})

	t.Run("mark draft moved rolls back and preserves recorded identity", func(t *testing.T) {
		dbPath, sqlDB, reg, outbox, projectID := setupPromotionOutboxFixture(t, true)
		const recordedIdentity = "dev=7:ino=777"
		testutil.FailErr(t, "seed valid draft identity", reg.RecordPromotionDraftIdentity(ctx, projectID, recordedIdentity))
		beforeEvents := countProjectOutboxEvents(t, sqlDB, projectID)
		beforeNotifies := outbox.notifications
		outbox.fail = errInjected

		err := reg.MarkPromotionDraftMoved(ctx, projectID)
		if !errors.Is(err, errInjected) {
			t.Fatalf("MarkPromotionDraftMoved err = %v want injected %v", err, errInjected)
		}
		if got := countProjectOutboxEvents(t, sqlDB, projectID); got != beforeEvents {
			t.Fatalf("outbox events after move rollback = %d want %d", got, beforeEvents)
		}
		if outbox.notifications != beforeNotifies {
			t.Fatalf("notifications after move rollback = %d want %d", outbox.notifications, beforeNotifies)
		}

		testutil.FailErr(t, "close store", sqlDB.Close())
		reopenedDB := testdbfixture.OpenPath(t, dbPath)
		got, err := project.NewSQLRegistry(reopenedDB).GetPromotion(ctx, projectID)
		testutil.FailErr(t, "read promotion after reopen", err)
		if got == nil || got.DraftIdentity != recordedIdentity || got.DraftMoved {
			t.Fatalf("rolled-back move corrupted state: %#v want identity=%q moved=false", got, recordedIdentity)
		}
	})
}
