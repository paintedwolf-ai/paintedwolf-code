package store

import (
	"context"
	"database/sql"
	"fmt"
	"strings"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/pkg/api"
)

// SummaryQuery selects top-level project chats.
type SummaryQuery struct {
	ProjectID string
	// Archived selects archived chats.
	Archived bool
	// Pinned narrows to pinned (true) or unpinned (false) chats; nil keeps both.
	Pinned *bool
	// TitleQuery matches a case-insensitive title substring.
	TitleQuery string
	Sort       api.SessionListSort
	Order      api.SessionListOrder
	Limit      int
	Cursor     string
	After      *SummaryCursor
}

type SummaryCursor struct {
	Value string `json:"value"`
	ID    string `json:"id"`
}

type SummaryPage struct {
	Sessions []api.SessionSummary
	Total    int
	Next     *SummaryCursor
}

func (q SummaryQuery) effectiveLimit() int {
	if q.Limit <= 0 {
		return api.DefaultSessionListLimit
	}
	if q.Limit > api.MaxSessionListLimit {
		return api.MaxSessionListLimit
	}
	return q.Limit
}

func (q SummaryQuery) sortExpression() string {
	switch q.Sort {
	case api.SessionListSortTitle:
		return "unicode_lower(COALESCE(s.title, ''))"
	case api.SessionListSortCreated:
		return "s.created_at"
	case api.SessionListSortPin:
		return pinRankSortExpression
	default:
		return "s.activity_at"
	}
}

// pinRankSortExpression compares ranks as fixed-width text, matching the cursor
// value. The pin sort applies only to pinned chats, so the rank is never null.
const pinRankSortExpression = "printf('%020d', s.pin_rank)"

// orderClause uses only closed sort values.
func (q SummaryQuery) orderClause() string {
	desc := q.Order != api.SessionListOrderAsc
	dir := "ASC"
	if desc {
		dir = "DESC"
	}
	return fmt.Sprintf("%s %s, s.id %s", q.sortExpression(), dir, dir)
}

// escapeLike preserves literal LIKE wildcards.
func escapeLike(s string) string {
	s = strings.ReplaceAll(s, `\`, `\\`)
	s = strings.ReplaceAll(s, `%`, `\%`)
	s = strings.ReplaceAll(s, `_`, `\_`)
	return s
}

func sessionSummaryFilter(q SummaryQuery) (string, []any) {
	archived := "s.archived_at IS NULL"
	if q.Archived {
		archived = "s.archived_at IS NOT NULL"
	}
	pinned := ""
	if q.Pinned != nil {
		pinned = "\n\tAND s.pin_rank IS NULL"
		if *q.Pinned {
			pinned = "\n\tAND s.pin_rank IS NOT NULL"
		}
	}
	needle := escapeLike(strings.TrimSpace(q.TitleQuery))
	return `
	s.project_id = ?
	AND s.parent_session_id IS NULL
	AND ` + archived + pinned + `
	AND (? = '' OR unicode_lower(COALESCE(s.title, '')) LIKE '%' || unicode_lower(?) || '%' ESCAPE '\')`,
		[]any{strings.TrimSpace(q.ProjectID), needle, needle}
}

// ListProjectSummaries returns one chat page and its total.
func (s *sqlSessions) ListProjectSummaries(ctx context.Context, q SummaryQuery) (SummaryPage, error) {
	return listProjectSummariesSQL(ctx, s.core, q)
}

func listProjectSummariesSQL(ctx context.Context, s *sqlCore, q SummaryQuery) (SummaryPage, error) {
	if err := ctx.Err(); err != nil {
		return SummaryPage{}, err
	}
	filterSQL, filterArgs := sessionSummaryFilter(q)

	var total int
	countSQL := `SELECT COUNT(*) FROM sessions s WHERE` + filterSQL
	if err := s.db.QueryRowContext(ctx, countSQL, filterArgs...).Scan(&total); err != nil {
		return SummaryPage{}, fmt.Errorf("count session summaries: %w", err)
	}

	listWhere := filterSQL
	listArgs := append([]any(nil), filterArgs...)
	if q.After != nil {
		comparison := ">"
		if q.Order != api.SessionListOrderAsc {
			comparison = "<"
		}
		expression := q.sortExpression()
		listWhere += fmt.Sprintf("\n\tAND (%s %s ? OR (%s = ? AND s.id %s ?))",
			expression, comparison, expression, comparison)
		listArgs = append(listArgs, q.After.Value, q.After.Value, q.After.ID)
	}

	// #nosec G202 -- query fragments come from closed package constants.
	listSQL := `
SELECT s.id, s.project_id, s.owner_person_id, s.title, s.posture, COALESCE(s.mode, ''), s.started = 1, s.status, s.archived_at, s.pin_rank,
       s.created_at, s.activity_at,
       (SELECT COUNT(*) FROM messages m WHERE m.session_id = s.id) AS message_count,
       ` + q.sortExpression() + ` AS sort_key
FROM sessions s
WHERE` + listWhere + `
ORDER BY ` + q.orderClause() + `
LIMIT ?`
	limit := q.effectiveLimit()
	listArgs = append(listArgs, limit+1)
	rows, err := s.db.QueryContext(ctx, listSQL, listArgs...)
	if err != nil {
		return SummaryPage{}, fmt.Errorf("list session summaries: %w", err)
	}
	defer func() { _ = rows.Close() }()

	out, sortKeys, err := scanProjectSummaryRows(rows)
	if err != nil {
		return SummaryPage{}, err
	}
	page := SummaryPage{Sessions: out, Total: total}
	if len(page.Sessions) > limit {
		page.Sessions = page.Sessions[:limit]
		lastIdx := len(page.Sessions) - 1
		cursor := SummaryCursor{Value: sortKeys[lastIdx], ID: page.Sessions[lastIdx].ID}
		page.Next = &cursor
	}
	return page, nil
}

func scanProjectSummaryRows(rows *sql.Rows) ([]api.SessionSummary, []string, error) {
	out := []api.SessionSummary{}
	sortKeys := []string{}
	for rows.Next() {
		var (
			row                   api.SessionSummary
			title, arch           sql.NullString
			pin                   sql.NullInt64
			createdAt, activityAt string
			posture, status       string
			sortKey               string
		)
		if err := rows.Scan(&row.ID, &row.ProjectID, &row.OwnerPersonID, &title, &posture, &row.Mode, &row.Started, &status,
			&arch, &pin, &createdAt, &activityAt, &row.MessageCount, &sortKey); err != nil {
			return nil, nil, fmt.Errorf("scan session summary: %w", err)
		}
		row.Title = title.String
		row.Posture = api.SessionPosture(posture)
		row.Status = api.SessionStatus(status)
		var err error
		if row.CreatedAt, err = db.ParseTime(createdAt); err != nil {
			return nil, nil, err
		}
		if row.ActivityAt, err = db.ParseTime(activityAt); err != nil {
			return nil, nil, err
		}
		if row.ArchivedAt, err = db.TimePtrFromNull(arch); err != nil {
			return nil, nil, err
		}
		if pin.Valid {
			rank := int(pin.Int64)
			row.PinRank = &rank
		}
		out = append(out, row)
		sortKeys = append(sortKeys, sortKey)
	}
	if err := rows.Err(); err != nil {
		return nil, nil, err
	}
	return out, sortKeys, nil
}
