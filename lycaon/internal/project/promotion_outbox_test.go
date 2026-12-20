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
	inner         *eventoutbox.Store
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
	const privateIdentity = "dev=42:ino=9001:private-draft-identity"

	beforeEvents := countProjectOutboxEvents(t, sqlDB, projectID)
	beforeNotifies := outbox.notifications

	testutil.FailErr(t, "record draft identity", reg.RecordPromotionDraftIdentity(ctx, projectID, privateIdentity))
	if got := countProjectOutboxEvents(t, sqlDB, projectID); got != beforeEvents+1 {
		t.Fatalf("outbox events after RecordPromotionDraftIdentity = %d want %d", got, beforeEvents+1)
	}
	if outbox.notifications != beforeNotifies+1 {
		t.Fatalf("notifications after RecordPromotionDraftIdentity = %d want %d", outbox.notifications, beforeNotifies+1)
	}
	raw := latestProjectOutboxPayload(t, sqlDB, projectID)
	if strings.Contains(raw, privateIdentity) || strings.Contains(raw, "draft_identity") {
		t.Fatalf("public outbox payload leaked private draft identity: %s", raw)
	}
	var ev api.ProjectEvent
	testutil.FailErr(t, "decode identity event", json.Unmarshal([]byte(raw), &ev))
	if ev.Action != api.ProjectEventUpdated || ev.Project == nil || ev.Project.Promotion == nil || ev.Project.Promotion.Phase != string(project.PromotionCommitted) {
		t.Fatalf("unexpected project event after RecordPromotionDraftIdentity: %#v", ev)
	}

	testutil.FailErr(t, "mark draft moved", reg.MarkPromotionDraftMoved(ctx, projectID))
	if got := countProjectOutboxEvents(t, sqlDB, projectID); got != beforeEvents+2 {
		t.Fatalf("outbox events after MarkPromotionDraftMoved = %d want %d", got, beforeEvents+2)
	}
	if outbox.notifications != beforeNotifies+2 {
		t.Fatalf("notifications after MarkPromotionDraftMoved = %d want %d", outbox.notifications, beforeNotifies+2)
	}
	raw = latestProjectOutboxPayload(t, sqlDB, projectID)
	if strings.Contains(raw, privateIdentity) || strings.Contains(raw, "draft_identity") {
		t.Fatalf("public outbox payload leaked private draft identity after move: %s", raw)
	}
	ev = api.ProjectEvent{}
	testutil.FailErr(t, "decode moved event", json.Unmarshal([]byte(raw), &ev))
	if ev.Action != api.ProjectEventUpdated || ev.Project == nil || ev.Project.Promotion == nil || ev.Project.Promotion.Phase != string(project.PromotionCommitted) {
		t.Fatalf("unexpected project event after MarkPromotionDraftMoved: %#v", ev)
	}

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

	t.Run("write-once draft identity duplicate rejected", func(t *testing.T) {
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
		got, err := reg.GetPromotion(ctx, projectID)
		testutil.FailErr(t, "read promotion", err)
		if got.DraftIdentity != "id-first" {
			t.Fatalf("draft identity = %q want id-first", got.DraftIdentity)
		}
	})
}

func TestPromotionCleanupMutatorsRollBackOnOutboxFailure(t *testing.T) {
	ctx := t.Context()
	dbPath, sqlDB, reg, outbox, projectID := setupPromotionOutboxFixture(t, true)
	outbox.fail = errors.New("outbox enqueue failed")
	beforeEvents := countProjectOutboxEvents(t, sqlDB, projectID)
	beforeNotifies := outbox.notifications

	if err := reg.RecordPromotionDraftIdentity(ctx, projectID, "id-rolled-back"); err == nil {
		t.Fatal("RecordPromotionDraftIdentity succeeded despite outbox failure")
	}
	if err := reg.MarkPromotionDraftMoved(ctx, projectID); err == nil {
		t.Fatal("MarkPromotionDraftMoved succeeded despite outbox failure")
	}
	if got := countProjectOutboxEvents(t, sqlDB, projectID); got != beforeEvents {
		t.Fatalf("outbox events after rollback = %d want %d", got, beforeEvents)
	}
	if outbox.notifications != beforeNotifies {
		t.Fatalf("notifications after rollback = %d want %d", outbox.notifications, beforeNotifies)
	}

	testutil.FailErr(t, "close store", sqlDB.Close())
	reopenedDB := testdbfixture.OpenPath(t, dbPath)
	got, err := project.NewSQLRegistry(reopenedDB).GetPromotion(ctx, projectID)
	testutil.FailErr(t, "read promotion after reopen", err)
	if got == nil || got.DraftIdentity != "" || got.DraftMoved {
		t.Fatalf("rolled-back promotion persisted state: %#v", got)
	}
}
