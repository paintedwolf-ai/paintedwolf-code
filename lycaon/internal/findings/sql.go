package findings

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/eventoutbox"
	"github.com/lycaon/lycaon/internal/events"
	"github.com/lycaon/lycaon/internal/timelayout"
	"github.com/lycaon/lycaon/pkg/api"
)

// SQLStore is the durable Store backed by the findings table.
type SQLStore struct {
	database db.Handle
	queries  *db.Queries
	outbox   *eventoutbox.Outbox
}

var _ Store = (*SQLStore)(nil)

// NewSQLStore returns a findings store backed by database.
func NewSQLStore(database db.Handle) *SQLStore {
	return &SQLStore{database: database, queries: db.New(database)}
}

// SetEventOutbox attaches the host's authoritative event outbox for atomic
// finding delivery notifications.
func (s *SQLStore) SetEventOutbox(outbox *eventoutbox.Outbox) {
	if s != nil {
		s.outbox = outbox
	}
}

func (s *SQLStore) Append(ctx context.Context, sessionID, agent, summary, ref, body string) (bool, error) {
	if s == nil || s.queries == nil {
		return false, fmt.Errorf("findings store not configured")
	}
	key := strings.TrimSpace(sessionID)
	agent, summary, ref = normalizeFindingFields(agent, summary, ref)
	if key == "" || summary == "" {
		return false, fmt.Errorf("finding identity is incomplete")
	}
	tx, err := s.database.BeginTx(ctx, nil)
	if err != nil {
		return false, fmt.Errorf("begin finding append: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	qtx := s.queries.WithTx(tx)
	inserted, err := qtx.InsertFinding(ctx, db.InsertFindingParams{
		SessionID: key,
		Agent:     agent,
		Summary:   summary,
		Body:      body,
		Ref:       ref,
		CreatedAt: timelayout.Format(time.Now().UTC()),
	})
	if err != nil || inserted == 0 {
		return false, err
	}
	seq, err := qtx.FindFindingID(ctx, db.FindFindingIDParams{SessionID: key, Agent: agent, Summary: summary, Ref: ref, Body: body})
	if err != nil {
		return false, fmt.Errorf("read appended finding: %w", err)
	}
	projectID, err := qtx.GetSessionProjectID(ctx, key)
	if err != nil {
		return false, fmt.Errorf("read finding project: %w", err)
	}
	if err := s.announceTx(ctx, tx, projectID, key, FormatFindingID(key, seq)); err != nil {
		return false, err
	}
	if err := tx.Commit(); err != nil {
		return false, fmt.Errorf("commit finding append: %w", err)
	}
	s.outbox.Notify()
	return true, nil
}

// announceTx enqueues the chat's new findings revision in the transaction that
// changes it. change names the change within the chat.
func (s *SQLStore) announceTx(ctx context.Context, tx *sql.Tx, projectID, rootSession, change string) error {
	revision, err := s.queries.WithTx(tx).FindingsRevision(ctx, rootSession)
	if err != nil {
		return fmt.Errorf("read findings revision: %w", err)
	}
	key := events.PublishKey{
		Project:        strings.TrimSpace(projectID),
		Session:        rootSession,
		Facet:          "shared_findings",
		EventID:        "shared_findings:" + change,
		EntityRevision: uint64(revision),
	}
	if err := s.outbox.EnqueueTx(ctx, tx, api.EventTopicFindings, key, api.FindingsEvent{Revision: uint64(revision)}); err != nil {
		return fmt.Errorf("enqueue findings revision %d: %w", revision, err)
	}
	return nil
}

func findingFromRow(row db.ListSharedFindingsRow) Finding {
	ts, err := db.ParseTime(row.CreatedAt)
	if err != nil || ts.IsZero() {
		ts, _ = time.Parse(time.RFC3339, row.CreatedAt)
	}
	return Finding{ID: row.ID, Summary: row.Summary, Ref: row.Ref, Body: row.Body, HasBody: row.HasBody != 0, TS: ts}
}
