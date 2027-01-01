package findings

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"strconv"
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
	tx, err := s.database.BeginTx(ctx, nil)
	if err != nil {
		return false, fmt.Errorf("begin finding append: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	_, appended, err := s.appendTx(ctx, tx, sessionID, agent, summary, ref, body)
	if err != nil || !appended {
		return false, err
	}
	if err := tx.Commit(); err != nil {
		return false, fmt.Errorf("commit finding append: %w", err)
	}
	s.outbox.Notify()
	return true, nil
}

// appendTx returns the finding's sequence. A finding its author has already
// recorded keeps the one it has.
func (s *SQLStore) appendTx(ctx context.Context, tx *sql.Tx, sessionID, agent, summary, ref, body string) (seq int64, appended bool, err error) {
	key := strings.TrimSpace(sessionID)
	agent, summary, ref = normalizeFindingFields(agent, summary, ref)
	if key == "" || summary == "" {
		return 0, false, fmt.Errorf("finding identity is incomplete")
	}
	qtx := s.queries.WithTx(tx)
	seq, err = qtx.FindFindingID(ctx, db.FindFindingIDParams{SessionID: key, Agent: agent, Summary: summary, Ref: ref, Body: body})
	if err == nil {
		return seq, false, nil
	}
	if !db.IsNoRows(err) {
		return 0, false, fmt.Errorf("read finding: %w", err)
	}
	seq, err = qtx.InsertFinding(ctx, db.InsertFindingParams{
		SessionID: key, Agent: agent, Summary: summary, Ref: ref, Body: body, CreatedAt: timelayout.Format(time.Now().UTC()),
	})
	if err != nil {
		return 0, false, fmt.Errorf("insert finding: %w", err)
	}
	projectID, err := qtx.GetSessionProjectID(ctx, key)
	if err != nil {
		return 0, false, fmt.Errorf("read finding project: %w", err)
	}
	return seq, true, s.announceTx(ctx, tx, projectID, key, seq)
}

// FormatFindingID returns the stable finding_id key for a session sequence.
func FormatFindingID(rootSession string, seq int64) string {
	return fmt.Sprintf("%s:%d", strings.TrimSpace(rootSession), seq)
}

// ParseFindingID parses a finding_id produced by FormatFindingID for rootSession.
func ParseFindingID(rootSession, findingID string) (int64, bool) {
	prefix := strings.TrimSpace(rootSession) + ":"
	raw, ok := strings.CutPrefix(findingID, prefix)
	if !ok || raw == "" {
		return 0, false
	}
	seq, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || seq <= 0 {
		return 0, false
	}
	return seq, true
}

// announceTx enqueues one finding's update in the transaction that inserts it.
func (s *SQLStore) announceTx(ctx context.Context, tx *sql.Tx, projectID, rootSession string, seq int64) error {
	if seq < 1 {
		return fmt.Errorf("invalid finding sequence %d", seq)
	}
	key := events.PublishKey{
		Project:        strings.TrimSpace(projectID),
		Session:        rootSession,
		Facet:          "shared_findings",
		EntityRevision: uint64(seq),
	}
	if err := s.outbox.EnqueueTx(ctx, tx, api.EventTopicFindings, key, api.FindingsEvent{Revision: uint64(seq)}); err != nil {
		return fmt.Errorf("enqueue finding %d: %w", seq, err)
	}
	return nil
}

func (s *SQLStore) recentPage(ctx context.Context, key, excludeAgent string, afterID int64, pageLimit int, since time.Time) ([]Finding, error) {
	if since.IsZero() {
		rows, err := s.queries.ListFindingsAfterID(ctx, db.ListFindingsAfterIDParams{
			SessionID: key, ID: afterID, ExcludeAgent: excludeAgent, PageLimit: int64(pageLimit),
		})
		if err != nil {
			return nil, err
		}
		scanned := make([]Finding, 0, len(rows))
		for _, row := range rows {
			scanned = append(scanned, findingFromRow(row.ID, row.Agent, row.Summary, row.Ref, row.Body, row.CreatedAt))
		}
		return scanned, nil
	}
	rows, err := s.queries.ListFindingsSinceAfterID(ctx, db.ListFindingsSinceAfterIDParams{
		SessionID:    key,
		CreatedAt:    timelayout.Format(since.UTC()),
		ExcludeAgent: excludeAgent,
		ID:           afterID,
		PageLimit:    int64(pageLimit),
	})
	if err != nil {
		return nil, err
	}
	scanned := make([]Finding, 0, len(rows))
	for _, row := range rows {
		scanned = append(scanned, findingFromRow(row.ID, row.Agent, row.Summary, row.Ref, row.Body, row.CreatedAt))
	}
	return scanned, nil
}

func (s *SQLStore) Recent(ctx context.Context, sessionID, excludeAgent string, afterID int64, limit int, since time.Time) ([]Finding, int64, error) {
	if s == nil || s.queries == nil {
		return nil, afterID, fmt.Errorf("findings store not configured")
	}
	key := strings.TrimSpace(sessionID)
	excludeAgent = strings.TrimSpace(excludeAgent)
	if limit > 0 {
		scanned, err := s.recentPage(ctx, key, excludeAgent, afterID, limit, since)
		if err != nil {
			return nil, afterID, err
		}
		var out []Finding
		for _, f := range scanned {
			if len(out) >= limit {
				break
			}
			afterID = max(afterID, f.ID)
			if excludeAgent != "" && f.Agent == excludeAgent {
				continue
			}
			out = append(out, f)
		}
		return out, afterID, nil
	}

	var out []Finding
	for {
		scanned, err := s.recentPage(ctx, key, excludeAgent, afterID, findingsPageSize, since)
		if err != nil {
			return nil, afterID, err
		}
		for _, f := range scanned {
			afterID = max(afterID, f.ID)
			if excludeAgent != "" && f.Agent == excludeAgent {
				continue
			}
			out = append(out, f)
		}
		if len(scanned) < findingsPageSize {
			break
		}
	}
	return out, afterID, nil
}

func (s *SQLStore) List(ctx context.Context, sessionID string, max int) ([]Finding, error) {
	if s == nil || s.queries == nil {
		return nil, fmt.Errorf("findings store not configured")
	}
	if max <= 0 {
		out, _, err := s.Recent(ctx, sessionID, "", 0, 0, time.Time{})
		return out, err
	}
	rows, err := s.queries.ListRecentFindings(ctx, db.ListRecentFindingsParams{
		SessionID: strings.TrimSpace(sessionID),
		Limit:     int64(max),
	})
	if err != nil {
		return nil, err
	}
	// Rows arrive newest-first; callers expect oldest-first.
	out := make([]Finding, len(rows))
	for i, r := range rows {
		out[len(rows)-1-i] = findingFromRow(r.ID, r.Agent, r.Summary, r.Ref, r.Body, r.CreatedAt)
	}
	return out, nil
}

func findingFromRow(id int64, agent, summary, ref, body, createdAt string) Finding {
	ts, err := db.ParseTime(createdAt)
	if err != nil || ts.IsZero() {
		ts, _ = time.Parse(time.RFC3339, createdAt)
	}
	return Finding{ID: id, Agent: agent, Summary: summary, Ref: ref, Body: body, HasBody: body != "", TS: ts}
}

func (s *SQLStore) Get(ctx context.Context, sessionID string, id int64) (Finding, error) {
	row, err := s.queries.GetFinding(ctx, db.GetFindingParams{SessionID: strings.TrimSpace(sessionID), ID: id})
	if db.IsNoRows(err) {
		return Finding{}, ErrNotFound
	}
	if err != nil {
		return Finding{}, err
	}
	return findingFromRow(row.ID, row.Agent, row.Summary, row.Ref, row.Body, row.CreatedAt), nil
}

func (s *SQLStore) Delivery(ctx context.Context, job string) (Delivery, error) {
	row, err := s.queries.LatestWorkerFindingDelivery(ctx, job)
	if db.IsNoRows(err) {
		return Delivery{}, nil
	}
	if err != nil {
		return Delivery{}, err
	}
	d := Delivery{Cursor: row.Cursor}
	err = json.Unmarshal([]byte(row.NotesJson), &d.Notes)
	return d, err
}
func (s *SQLStore) CommitDelivery(ctx context.Context, job, response string, d Delivery) error {
	raw, err := json.Marshal(d.Notes)
	if err != nil {
		return err
	}
	return s.queries.RecordWorkerFindingDelivery(ctx, db.RecordWorkerFindingDeliveryParams{WorkerJobID: job, ResponseID: response, Cursor: d.Cursor, NotesJson: string(raw)})
}
