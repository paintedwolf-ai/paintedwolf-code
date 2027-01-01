package recall

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/lycaon/lycaon/internal/session/workercompletion"
)

const (
	historyBodyRunes    = 4096
	historyPreviewRunes = 120
)

// ErrHistoryCoordinates identifies an invalid recovery request.
type ErrHistoryCoordinates struct {
	Field  string
	Reason string
	Defect HistoryDefect
}

// HistoryDefect classifies which history coordinate a request got wrong.
type HistoryDefect string

const (
	HistoryDefectNone   HistoryDefect = ""
	HistoryDefectMode   HistoryDefect = "mode"
	HistoryDefectBounds HistoryDefect = "bounds"
	HistoryDefectBody   HistoryDefect = "body"
	HistoryDefectSearch HistoryDefect = "search"
)

func (e *ErrHistoryCoordinates) Error() string { return "recall: " + e.Reason }

const historyText = `COALESCE(NULLIF(content,''),json_extract(NULLIF(tool_result_json,''),'$.content'),'')`

// historyReadable selects what this session showed its reader: the chat itself
// and the workers' reports delivered into it, which the chat shows as cards.
const historyReadable = `(search_visible OR NULLIF(worker_summary_json,'') IS NOT NULL)`

const historyPreview = `COALESCE(NULLIF(` + historyText + `,''),NULLIF(` + historyCalls + `,'[]'),'')`

const historySearchEnvelope = `COALESCE(evidence_handles_json,'') || ' ' || COALESCE(` + historyCalls + `,'') || ' ' || COALESCE(json_remove(NULLIF(tool_result_json,''),'$.content'),'')`

// HistoryRequest addresses recorded rows in the caller's own session.
type HistoryRequest struct {
	Format     string `json:"format,omitempty"`
	BodyRunes  int    `json:"body_runes,omitempty"`
	Search     string `json:"search,omitempty"`
	AfterOrd   int64  `json:"after_ord"`
	ThroughOrd int64  `json:"through_ord"`
	SourceSeq  int64  `json:"source_seq,omitempty"`
	MessageID  string `json:"message_id,omitempty"`
	Offset     int    `json:"offset,omitempty"`
}

type HistoryContinuation struct {
	History HistoryRequest `json:"history"`
	Limit   int            `json:"limit,omitempty"`
}

// HistoryPage is an ordinal index or a bounded recorded body.
type HistoryPage struct {
	Format        string         `json:"format,omitempty"`
	Entries       []HistoryEntry `json:"entries"`
	NextAfterOrd  int64          `json:"next_after_ord,omitempty"`
	NextOffset    *int           `json:"next_offset,omitempty"`
	ThroughOrd    int64          `json:"through_ord"`
	SourceChanged bool           `json:"source_changed"`
	Recorded      bool           `json:"recorded"`
}

// HistoryEntry retains observation coordinates without promoting their authority.
type HistoryEntry struct {
	Record    *HistoryRequest `json:"record_request,omitempty"`
	MessageID string          `json:"message_id"`
	Ord       int64           `json:"ord"`
	Role      string          `json:"role"`
	Handles   []string        `json:"handles,omitempty"`
	Content   string          `json:"content"`
	Runes     int             `json:"runes"`
	Offset    int             `json:"offset,omitempty"`
	Seq       int64           `json:"seq"`
}

func (s *Service) history(ctx context.Context, req Request) (*Result, error) {
	if err := validateHistoryRequest(req); err != nil {
		return nil, err
	}
	coordinates := *req.History
	h := &coordinates
	tx, err := s.db.BeginReadTx(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	var project string
	if err := tx.QueryRowContext(ctx, "SELECT project_id FROM sessions WHERE id = ?", req.Caller.SessionID).Scan(&project); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return &Result{Resolution: ResolutionRecordDeleted, ScopeStated: "this session only", History: &HistoryPage{Recorded: true}}, nil
		}
		return nil, err
	}
	if project != req.Caller.ProjectID {
		return nil, &ErrScopeDenied{Role: req.Caller.Role(), Widen: WidenDefault}
	}
	page := &HistoryPage{ThroughOrd: h.ThroughOrd, Recorded: true, Entries: []HistoryEntry{}}
	if h.MessageID != "" {
		err = historyBody(ctx, tx, req.Caller.SessionID, h, page)
	} else {
		err = historyIndex(ctx, tx, req.Caller.SessionID, h, req.Limit, page)
	}
	if err != nil {
		return nil, err
	}
	if h.ThroughOrd == 0 && len(page.Entries) == 1 {
		h.ThroughOrd = page.Entries[0].Ord
		page.ThroughOrd = h.ThroughOrd
	}
	for _, entry := range page.Entries {
		if h.SourceSeq > 0 && entry.Seq > h.SourceSeq {
			page.SourceChanged = true
		}
	}
	out := &Result{NextRequest: historyContinuation(h, req.Limit, page), Resolution: ResolutionMatched, ScopeStated: "this session only", History: page,
		Count:     Count{Value: len(page.Entries), Relation: RelationExact},
		Truncated: page.NextAfterOrd > 0 || page.NextOffset != nil}
	if len(page.Entries) == 0 {
		out.Resolution = ResolutionNoMatchInScope
		var present bool
		if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM messages WHERE session_id = ? AND "+historyReadable+" LIMIT 1)", req.Caller.SessionID).Scan(&present); err != nil {
			return nil, err
		}
		if !present {
			out.Resolution = ResolutionScopeEmpty
		}
	}
	if out.Truncated {
		out.Count.Relation = RelationAtLeast
	}
	out.Receipt = Receipt{Tool: ToolName, PathsTouched: len(page.Entries), Truncated: out.Truncated}
	for _, entry := range page.Entries {
		out.Receipt.BytesReturned += len(entry.Content)
	}
	return out, nil
}

func historyContinuation(current *HistoryRequest, limit int, page *HistoryPage) *HistoryContinuation {
	next := *current
	switch {
	case page.NextOffset != nil:
		next.Offset = *page.NextOffset
		next.Format = page.Format
		if next.SourceSeq == 0 && len(page.Entries) == 1 {
			next.SourceSeq = page.Entries[0].Seq
		}
	case page.NextAfterOrd > 0:
		next.AfterOrd = page.NextAfterOrd
	default:
		return nil
	}
	return &HistoryContinuation{History: next, Limit: limit}
}

func historyIndex(ctx context.Context, tx *sql.Tx, session string, h *HistoryRequest, limit int, page *HistoryPage) error {
	page.Format = "index"
	if limit <= 0 {
		limit = DefaultLimit
	}
	limit = min(limit, MaxLimit)
	const historyTermMatch = `instr(lower(` + historyPreview + ` || ' ' || ` + historySearchEnvelope + `), ?) > 0`
	query := `SELECT id, ord, role, substr(` + historyPreview + `,1,?), length(` + historyPreview + `), COALESCE(evidence_handles_json,'[]'), seq
  FROM messages WHERE session_id = ? AND ord > ? AND ord <= ? AND ` + historyReadable + ` ORDER BY ord LIMIT ?`
	args := []any{historyPreviewRunes, session, h.AfterOrd, h.ThroughOrd, limit + 1}
	if terms := strings.Fields(h.Search); len(terms) > 0 {
		ftsTerms := make([]string, len(terms))
		for i, term := range terms {
			ftsTerms[i] = `"` + strings.ReplaceAll(term, `"`, `""`) + `"`
		}
		args = []any{historyPreviewRunes, session, h.AfterOrd, h.ThroughOrd, strings.Join(ftsTerms, " AND ")}
		for i := range 8 {
			args = append(args, strings.ToLower(terms[min(i, len(terms)-1)]))
		}
		args = append(args, limit+1)
		query = `SELECT id, ord, role, substr(` + historyPreview + `,1,?), length(` + historyPreview + `), COALESCE(evidence_handles_json,'[]'), seq
  FROM messages WHERE session_id = ? AND ord > ? AND ord <= ? AND ` + historyReadable + `
  AND (rowid IN (SELECT rowid FROM messages_fts WHERE messages_fts MATCH ?) OR (` +
			historyTermMatch + ` AND ` + historyTermMatch + ` AND ` + historyTermMatch + ` AND ` + historyTermMatch + ` AND ` +
			historyTermMatch + ` AND ` + historyTermMatch + ` AND ` + historyTermMatch + ` AND ` + historyTermMatch + `))
  ORDER BY ord LIMIT ?`
	}
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		if len(page.Entries) == limit {
			page.NextAfterOrd = page.Entries[len(page.Entries)-1].Ord
			break
		}
		entry, err := scanHistoryEntry(rows)
		if err != nil {
			return err
		}
		entry.Record = &HistoryRequest{Format: "record", ThroughOrd: h.ThroughOrd, MessageID: entry.MessageID,
			SourceSeq: entry.Seq, BodyRunes: h.BodyRunes}
		page.Entries = append(page.Entries, entry)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	_ = rows.Close()
	return showReports(ctx, tx, session, page.Entries, 0, historyPreviewRunes)
}

// showReports gives each entry that is a worker's report the text the report
// was delivered with, width runes of it from offset. The row stores it inside
// its envelope.
func showReports(ctx context.Context, tx *sql.Tx, session string, entries []HistoryEntry, offset, width int) error {
	for i := range entries {
		var stored string
		err := tx.QueryRowContext(ctx, "SELECT content FROM messages WHERE session_id = ? AND id = ? AND NULLIF(worker_summary_json,'') IS NOT NULL", session, entries[i].MessageID).Scan(&stored)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return fmt.Errorf("read worker report: %w", err)
		}
		text := []rune(reportBody(stored))
		start := min(offset, len(text))
		entries[i].Content, entries[i].Runes = string(text[start:min(start+width, len(text))]), len(text)
	}
	return nil
}

// reportBody is the delivered text in a worker report's envelope.
func reportBody(envelope string) string {
	if env, ok := workercompletion.ParseWorkerCompletionEnvelope(envelope); ok {
		return workercompletion.FormatWorkerReportBody(env)
	}
	return envelope
}

func historyBody(ctx context.Context, tx *sql.Tx, session string, h *HistoryRequest, page *HistoryPage) error {
	text := historyText
	page.Format = "text"
	if h.Format == "record" {
		text, page.Format = historyRecord, "record"
	}
	width := historyBodyRunes
	if h.BodyRunes > 0 {
		width = h.BodyRunes
	}
	row := tx.QueryRowContext(ctx, `SELECT id, ord, role, substr(`+text+`,?,?), length(`+text+`), COALESCE(evidence_handles_json,'[]'), seq
  FROM messages WHERE session_id = ? AND id = ? AND ord > ? AND (? = 0 OR ord <= ?) AND `+historyReadable, h.Offset+1, width, session, h.MessageID, h.AfterOrd, h.ThroughOrd, h.ThroughOrd)
	entry, err := scanHistoryEntry(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	entry.Offset = h.Offset
	page.Entries = append(page.Entries, entry)
	if h.Format != "record" {
		if err := showReports(ctx, tx, session, page.Entries, h.Offset, width); err != nil {
			return err
		}
		entry = page.Entries[len(page.Entries)-1]
	}
	if next := h.Offset + utf8.RuneCountInString(entry.Content); next < entry.Runes {
		page.NextOffset = &next
	}
	return nil
}

func scanHistoryEntry(row interface{ Scan(...any) error }) (HistoryEntry, error) {
	var entry HistoryEntry
	var handles string
	if err := row.Scan(&entry.MessageID, &entry.Ord, &entry.Role, &entry.Content, &entry.Runes, &handles, &entry.Seq); err != nil {
		return entry, err
	}
	if err := json.Unmarshal([]byte(handles), &entry.Handles); err != nil {
		return entry, fmt.Errorf("recall history handles: %w", err)
	}
	return entry, nil
}
