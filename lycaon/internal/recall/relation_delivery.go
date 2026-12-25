package recall

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"sync"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/recordrelations"
)

// statementWork keeps what the reads of one SQL statement share, so a join that
// asks for one result at a time reads each chat once.
type statementWork struct {
	mu    sync.Mutex
	scope *recordrelations.StatementScope
	facts *statementFacts
}

type statementFacts struct {
	// attached holds the folders of each project that is not the caller's.
	attached map[string]map[string]bool
	sessions map[string]sessionResults
	// programs holds the messages of each session tree by command program.
	programs map[string]map[string]delivery
	// sources holds what the caller found at each place it was asked about.
	sources map[endpoint]SourceNow
}

// sessionResults is what one session says about its results, by handle.
type sessionResults struct {
	delivered map[string]delivery
	projected map[string]projection
}

// delivery is the message that holds a result.
type delivery struct {
	messageID, createdAt, runID, tool, outcome, code string
	exitCode                                         sql.NullInt64
}

type projection struct {
	removed, verified bool
	removedAt         string
}

func (w *statementWork) use(ctx context.Context, read func(*statementFacts) error) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	scope := recordrelations.StatementScopeFrom(ctx)
	if w.facts == nil || scope == nil || w.scope != scope {
		w.scope = scope
		w.facts = &statementFacts{
			attached: map[string]map[string]bool{}, sessions: map[string]sessionResults{}, programs: map[string]map[string]delivery{},
			sources: map[endpoint]SourceNow{},
		}
	}
	return read(w.facts)
}

const deliveryColumns = `m.id, m.ts, COALESCE(m.workflow_run_id,''), COALESCE(json_extract(m.result,'$.tool'),''),
	COALESCE(json_extract(m.result,'$.outcome'),''), COALESCE(json_extract(m.result,'$.codes[0]'),''),
	json_extract(m.result,'$.command_program.status_code')`

func (d *delivery) columns() []any {
	return []any{&d.messageID, &d.createdAt, &d.runID, &d.tool, &d.outcome, &d.code, &d.exitCode}
}

// settle adds the message that holds a result, or the mark of its removal. A
// result of an earlier release has no recorded time and takes theirs.
func (f *statementFacts) settle(ctx context.Context, handle db.ReadHandle, o *observation) error {
	from, as := o.sessionID, o.handle
	if o.details.MintedIn != "" {
		from = o.details.MintedIn
	}
	if o.details.MintedWith != "" {
		as = o.details.MintedWith
	}
	session, known := f.sessions[from]
	if !known {
		var err error
		if session, err = readSessionResults(ctx, handle, from); err != nil {
			return err
		}
		f.sessions[from] = session
	}
	by, found := session.delivered[as]
	if !found && o.details.Program != "" {
		programs, known := f.programs[o.rootSessionID]
		if !known {
			var err error
			if programs, err = readPrograms(ctx, handle, o.rootSessionID); err != nil {
				return err
			}
			f.programs[o.rootSessionID] = programs
		}
		by, found = programs[o.details.Program]
	}
	mark := session.projected[as]
	o.removed, o.verified, o.createdAt = mark.removed, mark.verified, firstNonEmpty(o.details.RecordedAt, mark.removedAt)
	if found {
		o.messageID, o.createdAt = by.messageID, firstNonEmpty(o.details.RecordedAt, by.createdAt)
		o.outcome, o.code, o.exitCode = by.outcome, by.code, by.exitCode
		o.runID, o.tool = firstNonEmpty(by.runID, o.runID), firstNonEmpty(o.tool, by.tool)
	}
	return nil
}

// readSessionResults reads the messages and the marks in one snapshot, so a
// removal shows one or the other.
func readSessionResults(ctx context.Context, handle db.ReadHandle, sessionID string) (sessionResults, error) {
	out := sessionResults{delivered: map[string]delivery{}, projected: map[string]projection{}}
	tx, err := handle.BeginReadTx(ctx)
	if err != nil {
		return out, fmt.Errorf("read deliveries: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	err = eachRow(ctx, tx, `SELECT m.evidence_handles_json, `+deliveryColumns+`
		FROM (SELECT *, NULLIF(tool_result_json,'') AS result FROM messages WHERE session_id = ? AND role = 'tool' AND search_visible) m
		WHERE json_type(NULLIF(m.evidence_handles_json,'')) = 'array' ORDER BY m.ord`, []any{sessionID}, func(rows *sql.Rows) error {
		var by delivery
		var listed string
		if err := rows.Scan(append([]any{&listed}, by.columns()...)...); err != nil {
			return err
		}
		var handles []string
		if err := json.Unmarshal([]byte(listed), &handles); err != nil {
			return fmt.Errorf("handles of message %s: %w", by.messageID, err)
		}
		for _, name := range handles {
			if _, earlier := out.delivered[name]; !earlier {
				out.delivered[name] = by
			}
		}
		return nil
	})
	if err != nil {
		return out, fmt.Errorf("read deliveries: %w", err)
	}
	err = eachRow(ctx, tx, `SELECT handle, MAX(tombstoned), COALESCE(MIN(CASE WHEN tombstoned THEN ts END),''),
			MAX(CASE WHEN tombstoned THEN 0 ELSE COALESCE(verified,0) END)
		FROM evidence_index WHERE session_id = ? AND handle != '' GROUP BY handle`, []any{sessionID}, func(rows *sql.Rows) error {
		var name string
		var mark projection
		if err := rows.Scan(&name, &mark.removed, &mark.removedAt, &mark.verified); err != nil {
			return err
		}
		out.projected[name] = mark
		return nil
	})
	if err != nil {
		return out, fmt.Errorf("read removals: %w", err)
	}
	return out, nil
}

func readPrograms(ctx context.Context, handle db.ReadHandle, rootSessionID string) (map[string]delivery, error) {
	out := map[string]delivery{}
	err := eachRow(ctx, handle, `SELECT json_extract(m.result,'$.command_program.id'), `+deliveryColumns+`
		FROM (SELECT *, NULLIF(tool_result_json,'') AS result FROM messages WHERE role = 'tool' AND search_visible
			AND session_id IN (SELECT id FROM sessions WHERE root_session_id = ?)) m
		WHERE json_extract(m.result,'$.command_program.id') IS NOT NULL ORDER BY m.ord`, []any{rootSessionID}, func(rows *sql.Rows) error {
		var by delivery
		var program string
		if err := rows.Scan(append([]any{&program}, by.columns()...)...); err != nil {
			return err
		}
		if _, earlier := out[program]; !earlier {
			out[program] = by
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("read program results: %w", err)
	}
	return out, nil
}

type queryer interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}

func eachRow(ctx context.Context, from queryer, query string, args []any, scan func(*sql.Rows) error) error {
	rows, err := from.QueryContext(ctx, query, args...)
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		if err := scan(rows); err != nil {
			return err
		}
	}
	return rows.Err()
}
