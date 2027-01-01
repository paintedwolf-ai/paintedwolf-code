package recall

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/search"
)

// maxRanked bounds the matches of one search. A statement that wants fewer says
// so with LIMIT.
const maxRanked = 200

// QueryError refuses a search whose query cannot be read, or that asks for the
// files as they are now.
type QueryError struct{ err error }

func (e *QueryError) Error() string { return e.err.Error() }
func (e *QueryError) Unwrap() error { return e.err }

// RejectCode implements recordrelations.CodedError.
func (e *QueryError) RejectCode() policycode.Code {
	var live *ErrLiveCodeRequested
	if errors.As(e.err, &live) {
		return policycode.RecallLiveCodeNotInScope
	}
	return policycode.RecallQueryInvalid
}

// RejectData implements recordrelations.CodedError.
func (e *QueryError) RejectData() map[string]any {
	var live *ErrLiveCodeRequested
	if errors.As(e.err, &live) {
		return map[string]any{"kind": live.Kind}
	}
	data := map[string]any{"reason": e.err.Error()}
	var parse *search.ParseError
	if errors.As(e.err, &parse) {
		data["field"], data["offset"], data["reason"] = parse.Field, parse.Offset, parse.Message
		data["recall_query_time_invalid"] = parse.TimeBound
	}
	return data
}

// search ranks the messages and recorded results that match the query. A result
// has the columns its observation has, and is left out where that one is.
func (r relationReader) search(ctx context.Context, req recordrelations.Request) ([]recordrelations.SearchRow, []recordrelations.Incomplete, error) {
	query, _ := req.Equal["query"].(string)
	if strings.TrimSpace(query) == "" {
		return nil, nil, &recordrelations.FilterRequiredError{Relation: recordrelations.Search, Column: "query"}
	}
	if err := validateQuery(query); err != nil {
		return nil, nil, &QueryError{err}
	}
	scope := r.scope(recordrelations.Search, req)
	plan, err := search.CompileQuery(strings.TrimSpace(query), compileContext(scope))
	if err != nil {
		return nil, nil, &QueryError{err}
	}
	if plan.Store == nil {
		return nil, nil, nil
	}
	searches, err := r.searchCalls(ctx, scope)
	if err != nil {
		return nil, nil, err
	}
	limit := maxRanked
	if req.First != nil && firstByRank(req.First.By) && req.First.Count > 0 {
		limit = int(min(req.First.Count, maxRanked))
	}
	plan.Store.Cap = limit + 1
	plan.Store.ExcludeHit = func(h search.Hit) bool {
		return h.Tombstoned || isToolCall(h) || isSelfReferentialRecallHit(h) || searches[h.SessionID+"\x00"+h.SourceRef]
	}
	found, err := r.router.Execute(ctx, plan, limit)
	if err != nil {
		return nil, nil, fmt.Errorf("search the records: %w", err)
	}
	if issues := issueStrings(found.Issues); len(issues) > 0 {
		return nil, nil, fmt.Errorf("search the records: %s", strings.Join(issues, ", "))
	}
	rows, hidden, err := r.searchRows(ctx, scope, found.Hits)
	if err != nil {
		return nil, nil, err
	}
	var gaps []recordrelations.Incomplete
	if hidden {
		gaps = append(gaps, withheld(recordrelations.Search))
	}
	// The statement's own LIMIT is no gap.
	if !found.Exhaustive && limit == maxRanked {
		gaps = append(gaps, recordrelations.Incomplete{Reason: recordrelations.ReasonBudget, Subject: string(recordrelations.Search), Count: 1})
	}
	return rows, gaps, nil
}

func (r relationReader) searchRows(ctx context.Context, scope Scope, hits []search.Hit) (rows []recordrelations.SearchRow, hidden bool, err error) {
	workers := map[string]string{}
	for worker, session := range r.caller.Topology.ChildWorkerSessions {
		workers[session] = worker
	}
	if top := r.caller.Topology; top.IsWorker {
		workers[top.SessionID] = top.WorkerID
	}
	seen := map[string]bool{}
	for _, h := range hits {
		row := recordrelations.SearchRow{
			Kind: firstNonEmpty(h.Kind, h.HitKind), SessionId: h.SessionID, MessageId: optional(h.MessageID),
			WorkerId: optional(workers[h.SessionID]), Tool: optional(h.Tool), Path: optional(cleanRecallPath(h.Path)), Url: optional(h.URL),
			Snippet: optional(clampChars(h.Snippet, SnippetMaxChars)), CreatedAt: optional(h.TS), RowUntrusted: h.Untrusted,
		}
		if handle := strings.TrimSpace(h.Handle); handle != "" {
			key := h.SessionID + "\x00" + handle
			if seen[key] {
				continue
			}
			seen[key] = true
			recorded, withheld, err := r.recorded(ctx, recordrelations.Request{Equal: map[string]any{"handle_id": handle, "session_id": h.SessionID}}, scope)
			if err != nil {
				return nil, false, err
			}
			hidden = hidden || withheld
			if withheld || len(recorded) > 0 && recorded[0].withheld {
				hidden = true
				continue
			}
			row.HandleId = &handle
			if len(recorded) > 0 {
				o := recorded[0].row()
				row.Kind, row.Tool, row.Path, row.Url = o.Kind, optional(o.Tool), o.Path, o.Url
				row.RowUntrusted = row.RowUntrusted || o.Untrusted != 0
				if o.MessageId != nil {
					row.MessageId, row.CreatedAt = o.MessageId, optional(o.CreatedAt)
				}
			}
		}
		row.Rank = int64(len(rows) + 1)
		rows = append(rows, row)
	}
	return rows, hidden, nil
}

// firstByRank reports that the first rows of an order are the best matches.
func firstByRank(by []recordrelations.Order) bool {
	return len(by) == 0 || by[0].Column == "rank" && !by[0].Desc
}

// isToolCall matches what was asked of a tool. What the tool answered is a match
// of its own.
func isToolCall(h search.Hit) bool {
	return h.HitKind == search.HitKindTool && h.Source == search.SourceMessage && strings.TrimSpace(h.Handle) == ""
}

// searchCalls names the calls whose own output is a search, which would repeat
// every query they were asked.
func (r relationReader) searchCalls(ctx context.Context, scope Scope) (map[string]bool, error) {
	where, args := scope.ScopeSQL("c.project_id", "c.session_id", "s.root_session_id")
	where = append(where, `EXISTS (SELECT 1 FROM json_each(e.statements_json,'$.statements') st, json_each(st.value,'$.relations') rel WHERE rel.value = ?)`)
	rows, err := r.db.QueryContext(ctx, `SELECT DISTINCT c.session_id, c.tool_call_id
		FROM invocation_program_executions e
		JOIN invocation_programs p ON p.id = e.program_id
		JOIN invocation_receipts c ON c.id = p.parent_receipt_id
		JOIN sessions s ON s.id = c.session_id
		WHERE e.statements_json <> '' AND `+strings.Join(where, " AND "), append(args, string(recordrelations.Search))...)
	if err != nil {
		return nil, fmt.Errorf("read earlier searches: %w", err)
	}
	defer func() { _ = rows.Close() }()
	out := map[string]bool{}
	for rows.Next() {
		var session, call string
		if err := rows.Scan(&session, &call); err != nil {
			return nil, fmt.Errorf("read earlier search: %w", err)
		}
		out[session+"\x00"+call] = true
	}
	return out, rows.Err()
}
