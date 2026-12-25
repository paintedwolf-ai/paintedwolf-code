package search

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"github.com/lycaon/lycaon/internal/db"
)

// ErrEvidenceNotFound means no evidence_index row matched the lookup keys.
var ErrEvidenceNotFound = errors.New("evidence index row not found")

// EvidenceSnippet is the host-managed body re-served for a search-hit reference.
type EvidenceSnippet struct {
	MessageID string
	HitKind   string
	SourceRef string
	Snippet   string
	SessionID string
	// Untrusted is the taint recorded when this content was indexed. It travels
	// with the snippet so a session that re-serves it inherits the taint.
	Untrusted bool
}

// LookupBySourceRef uses stored coordinates, with optional kind and session filters.
func LookupBySourceRef(ctx context.Context, database db.DBTX, projectID, sourceRef, hitKind, sessionID string) (EvidenceSnippet, error) {
	if database == nil {
		return EvidenceSnippet{}, ErrEvidenceNotFound
	}
	projectID = strings.TrimSpace(projectID)
	sourceRef = strings.TrimSpace(sourceRef)
	if projectID == "" || sourceRef == "" {
		return EvidenceSnippet{}, ErrEvidenceNotFound
	}
	hitKind = strings.TrimSpace(hitKind)
	sessionID = strings.TrimSpace(sessionID)

	query := `
		SELECT COALESCE(e.hit_kind, ''), COALESCE(e.source_ref, ''), COALESCE(e.snippet, ''), COALESCE(e.session_id, ''), COALESCE(e.untrusted, 0), COALESCE(e.message_id, '')
		FROM evidence_index e
		WHERE e.project_id = ? AND e.source_ref = ? AND ` + ReportedRowPredicate
	args := []any{projectID, sourceRef}
	if hitKind != "" {
		query += ` AND e.hit_kind = ?`
		args = append(args, hitKind)
	}
	if sessionID != "" {
		query += ` AND e.session_id = ?`
		args = append(args, sessionID)
	}
	// Ambiguous coordinates prefer untrusted content, then newest timestamp and ID.
	query += ` ORDER BY COALESCE(e.untrusted, 0) DESC, COALESCE(e.ts, '') DESC, e.id DESC LIMIT 1`

	var out EvidenceSnippet
	var untrusted int
	err := database.QueryRowContext(ctx, query, args...).Scan(&out.HitKind, &out.SourceRef, &out.Snippet, &out.SessionID, &untrusted, &out.MessageID)
	if errors.Is(err, sql.ErrNoRows) {
		return EvidenceSnippet{}, ErrEvidenceNotFound
	}
	if err != nil {
		return EvidenceSnippet{}, fmt.Errorf("evidence_index lookup: %w", err)
	}
	out.Untrusted = untrusted != 0
	return out, nil
}
