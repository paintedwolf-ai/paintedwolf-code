package recall

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/session/workercompletion"
	"github.com/lycaon/lycaon/pkg/api"
)

type transcriptRow struct {
	id, workerID, createdAt, body      string
	role                               api.MessageRole
	kind                               api.MessageKind
	ord, seq                           int64
	trust                              api.ContentTrustTier
	shortened, report                  bool
	handles, own, parts, calls, result string
}

func (r transcriptRow) untrusted() bool { return r.trust.Effective() != api.ContentTrustTierTrusted }

// ownHandles lists the handles of a message whose record is a result of its own,
// not a source that the call delivered.
const ownHandles = `(SELECT json_group_array(er.handle) FROM evidence_records er
	WHERE er.session_id = messages.session_id AND json_extract(er.line_ranges,'$.source_delivery') IS NULL
		AND er.handle IN (SELECT value FROM json_each(COALESCE(NULLIF(evidence_handles_json,''),'[]'))))`

// transcript reads the caller's own messages and the worker reports delivered to
// it, in order.
func (r relationReader) transcript(ctx context.Context, req recordrelations.Request) ([]transcriptRow, error) {
	pushed, pushedArgs := equalText(req, map[string]string{"message_id": "id"})
	where := append([]string{"session_id = ?", historyReadable}, pushed...)
	args := append([]any{r.caller.Topology.SessionID}, pushedArgs...)
	if ord, ok := req.Equal["ord"].(int64); ok {
		where, args = append(where, "ord = ?"), append(args, ord)
	}
	rows, err := r.db.QueryContext(ctx, `SELECT id, ord, role, kind,
			COALESCE((SELECT worker_id FROM worker_rounds WHERE job_id = messages.worker_job_id),''), ts, seq, `+historyText+`,
			trust_tier, COALESCE(json_type(NULLIF(compacted_chunk_json,'')) = 'object', FALSE), NULLIF(worker_summary_json,'') IS NOT NULL,
			COALESCE(NULLIF(evidence_handles_json,''),'[]'), `+ownHandles+`, COALESCE(NULLIF(content_parts_json,''),'[]'),
			`+historyCalls+`, COALESCE(json_remove(NULLIF(tool_result_json,''),'$.content','$.invocation'),'{}')
		FROM messages WHERE `+strings.Join(where, " AND ")+` ORDER BY ord`, args...)
	if err != nil {
		return nil, fmt.Errorf("read messages: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []transcriptRow
	for rows.Next() {
		var m transcriptRow
		if err := rows.Scan(&m.id, &m.ord, &m.role, &m.kind, &m.workerID, &m.createdAt, &m.seq, &m.body,
			&m.trust, &m.shortened, &m.report, &m.handles, &m.own, &m.parts, &m.calls, &m.result); err != nil {
			return nil, fmt.Errorf("read message: %w", err)
		}
		if m.report {
			m.body = reportBody(m.body)
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// reportBody is the delivered text in a worker report's envelope.
func reportBody(envelope string) string {
	if env, ok := workercompletion.ParseWorkerCompletionEnvelope(envelope); ok {
		return workercompletion.FormatWorkerReportBody(env)
	}
	return envelope
}

func (r relationReader) messages(ctx context.Context, req recordrelations.Request) ([]recordrelations.MessagesRow, []recordrelations.Incomplete, error) {
	rows, err := r.transcript(ctx, req)
	if err != nil {
		return nil, nil, err
	}
	out := make([]recordrelations.MessagesRow, 0, len(rows))
	for _, m := range rows {
		out = append(out, recordrelations.MessagesRow{
			MessageId: m.id, Ord: m.ord, Role: m.role, Kind: optional(m.kind), WorkerId: r.ownWorker(m.workerID),
			CreatedAt: m.createdAt, SourceSeq: m.seq, Body: m.body, RowUntrusted: m.untrusted(),
		})
	}
	return out, shortenedBodies(rows, req), nil
}

// shortenedBodies reports the messages whose stored text is a shortened form of
// the result they delivered.
func shortenedBodies(rows []transcriptRow, req recordrelations.Request) []recordrelations.Incomplete {
	if !req.Reads("body") {
		return nil
	}
	var out []recordrelations.Incomplete
	for _, m := range rows {
		if m.shortened {
			out = append(out, recordrelations.Incomplete{Reason: recordrelations.ReasonUnrecordedHistory, Subject: m.id, Count: 1})
		}
	}
	return out
}

func (r relationReader) messageParts(ctx context.Context, req recordrelations.Request) ([]recordrelations.MessagePartsRow, []recordrelations.Incomplete, error) {
	rows, err := r.transcript(ctx, req)
	if err != nil {
		return nil, nil, err
	}
	var out []recordrelations.MessagePartsRow
	for _, m := range rows {
		parts, err := m.split()
		if err != nil {
			return nil, nil, fmt.Errorf("read parts of message %s: %w", m.id, err)
		}
		out = append(out, parts...)
	}
	return out, shortenedBodies(rows, req), nil
}

// split orders a message's parts with tool calls last. Unanswered calls are
// dropped when a turn closes, so only their own call ID names them.
func (m transcriptRow) split() ([]recordrelations.MessagePartsRow, error) {
	var handles, own []string
	var contents []api.MessageContentPart
	var calls []api.ToolCall
	var result api.ToolResult
	for _, field := range []struct {
		raw  string
		into any
	}{{m.handles, &handles}, {m.own, &own}, {m.parts, &contents}, {m.calls, &calls}, {m.result, &result}} {
		if err := json.Unmarshal([]byte(field.raw), field.into); err != nil {
			return nil, err
		}
	}
	first := recordrelations.MessagePartsRow{Kind: PartKindText, Body: &m.body, RowUntrusted: m.untrusted()}
	if m.role == api.MessageRoleTool {
		args, err := argumentText(result.ToolArgs)
		if err != nil {
			return nil, err
		}
		first.Kind, first.Tool, first.ToolCallId, first.Arguments = PartKindToolResult, optional(result.Tool), optional(result.ToolCallID), args
		if len(own) == 1 {
			first.HandleId = &own[0]
			handles = slices.DeleteFunc(handles, func(handle string) bool { return handle == own[0] })
		}
	}
	parts := []recordrelations.MessagePartsRow{first}
	for i := range handles {
		parts = append(parts, recordrelations.MessagePartsRow{Kind: PartKindHandle, HandleId: &handles[i]})
	}
	for i := range contents {
		parts = append(parts, recordrelations.MessagePartsRow{
			Kind: PartKindContent, Body: &contents[i].Content, RowUntrusted: contents[i].TrustTier.Effective() != api.ContentTrustTierTrusted,
		})
	}
	for _, call := range calls {
		args, err := argumentText(call.Args)
		if err != nil {
			return nil, err
		}
		parts = append(parts, recordrelations.MessagePartsRow{
			Kind: PartKindToolCall, Tool: optional(call.Name), ToolCallId: optional(call.ID), Arguments: args,
		})
	}
	for i := range parts {
		parts[i].MessageId, parts[i].PartOrd, parts[i].SourceSeq = m.id, int64(i), m.seq
	}
	return parts, nil
}

func argumentText(args map[string]any) (*string, error) {
	if args == nil {
		return nil, nil
	}
	raw, err := json.Marshal(args)
	if err != nil {
		return nil, err
	}
	return optional(string(raw)), nil
}
