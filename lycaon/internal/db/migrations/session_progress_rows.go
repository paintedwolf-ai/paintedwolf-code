package migrations

import (
	"context"
	"database/sql"
	_ "embed"
	"errors"
	"strconv"
	"strings"
)

//go:embed session_progress_rows.sql
var sessionProgressRowsSQL []byte

//go:embed session_progress_row_tables.sql
var sessionProgressRowTablesSQL []byte

//go:embed session_progress_rows.go
var sessionProgressRowsSource []byte

var sessionProgressContentRetirement = Retirement{
	Table:   "session_progress",
	Column:  "content",
	Capture: `SELECT session_id, workflow_run_id, content FROM session_progress ORDER BY session_id`,
	Rebuild: `SELECT sp.session_id, sp.workflow_run_id, COALESCE(spi.ord, -1), COALESCE(spi.state, ''), COALESCE(spi.label, '')
FROM session_progress sp
LEFT JOIN session_progress_items spi ON spi.session_id = sp.session_id
ORDER BY sp.session_id, COALESCE(spi.ord, -1)`,
}

// SessionProgressRows extracts released checklist rows into session_progress_items
// and drops the retired Markdown content column.
func SessionProgressRows() Part {
	source := append(append([]byte(nil), sessionProgressRowsSQL...), sessionProgressRowTablesSQL...)
	source = append(source, sessionProgressRowsSource...)
	return Part{Source: source, Apply: migrateSessionProgressRows}
}

type shippedProgressRow struct {
	state string
	label string
}

type shippedProgressSession struct {
	sessionID string
	items     []shippedProgressRow
}

func migrateSessionProgressRows(ctx context.Context, tx *sql.Tx) error {
	if _, err := tx.ExecContext(ctx, string(sessionProgressRowsSQL)); err != nil {
		return err
	}
	if err := backfillProgressRows(ctx, tx); err != nil {
		return err
	}
	return DropReleased(ctx, tx, "source-manifests-and-command-records", sessionProgressContentRetirement)
}

func backfillProgressRows(ctx context.Context, tx *sql.Tx) error {
	if _, err := tx.ExecContext(ctx, string(sessionProgressRowTablesSQL)); err != nil {
		return err
	}
	after := ""
	for {
		batch, last, err := readShippedProgressBatch(ctx, tx, after)
		if err != nil {
			return err
		}
		if last == "" {
			break
		}
		for _, sess := range batch {
			for i, item := range sess.items {
				id := "p" + strconv.Itoa(i+1)
				if _, err := tx.ExecContext(ctx,
					`INSERT INTO session_progress_items (session_id, item_id, ord, state, label) VALUES (?, ?, ?, ?, ?)`,
					sess.sessionID, id, i, item.state, item.label,
				); err != nil {
					return err
				}
			}
			nextSeq := len(sess.items) + 1
			if _, err := tx.ExecContext(ctx,
				`UPDATE session_progress SET next_item_seq = ? WHERE session_id = ?`,
				nextSeq, sess.sessionID,
			); err != nil {
				return err
			}
		}
		after = last
	}
	return nil
}

func readShippedProgressBatch(ctx context.Context, tx *sql.Tx, after string) (batch []shippedProgressSession, last string, err error) {
	rows, err := tx.QueryContext(ctx,
		`SELECT session_id, content FROM session_progress WHERE session_id > ? ORDER BY session_id LIMIT 32`,
		after,
	)
	if err != nil {
		return nil, "", err
	}
	defer func() { err = errors.Join(err, rows.Close()) }()
	for rows.Next() {
		var sessionID, content string
		if err := rows.Scan(&sessionID, &content); err != nil {
			return nil, "", err
		}
		last = sessionID
		items := parseShippedChecklistItems(content)
		if len(items) == 0 {
			continue
		}
		batch = append(batch, shippedProgressSession{sessionID: sessionID, items: items})
	}
	return batch, last, rows.Err()
}

// parseShippedChecklistItems freezes the revision 4 checklist row grammar.
func parseShippedChecklistItems(content string) []shippedProgressRow {
	var items []shippedProgressRow
	for _, raw := range strings.Split(content, "\n") {
		line := strings.TrimSpace(raw)
		if line == "" {
			continue
		}
		search := 0
		for {
			idx, ok := findShippedMarker(line, search)
			if !ok {
				break
			}
			row, end, ok := parseShippedItemAt(line, idx)
			if !ok {
				search = idx + 1
				continue
			}
			items = append(items, row)
			if end <= idx {
				search = idx + 1
			} else {
				search = end
			}
		}
	}
	return items
}

func findShippedMarker(line string, start int) (int, bool) {
	for i := start; i < len(line); i++ {
		if line[i] != '-' && line[i] != '*' {
			continue
		}
		if i+2 >= len(line) || line[i+1] != ' ' || line[i+2] != '[' {
			continue
		}
		return i, true
	}
	return 0, false
}

func parseShippedItemAt(line string, start int) (shippedProgressRow, int, bool) {
	if start >= len(line) || (line[start] != '-' && line[start] != '*') {
		return shippedProgressRow{}, start, false
	}
	i := start + 1
	if i < len(line) && line[i] == ' ' {
		i++
	}
	if i+3 > len(line) || line[i] != '[' || line[i+2] != ']' {
		return shippedProgressRow{}, start, false
	}
	var state string
	switch line[i+1] {
	case ' ':
		state = "pending"
	case 'x', 'X':
		state = "done"
	case '~', '-':
		state = "na"
	case '>':
		state = "optional"
	default:
		return shippedProgressRow{}, start, false
	}
	j := i + 3
	if j < len(line) && line[j] == ' ' {
		j++
	}
	labelEnd := len(line)
	if next, found := findShippedMarker(line, j); found {
		labelEnd = next
	}
	label := strings.TrimSpace(line[j:labelEnd])
	if label == "" {
		return shippedProgressRow{}, start, false
	}
	return shippedProgressRow{state: state, label: label}, labelEnd, true
}
