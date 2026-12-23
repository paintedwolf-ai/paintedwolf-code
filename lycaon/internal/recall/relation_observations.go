package recall

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/pkg/api"
)

// Resolutions of a recorded result.
const (
	resolutionAvailable = "available"
	// resolutionRemoved: its message was removed.
	resolutionRemoved = "removed"
	// resolutionUnknown: no message holds it and nothing records a removal.
	resolutionUnknown = "unknown"
)

type observation struct {
	handle, sessionID, projectID           string
	kind, fidelity, tool, path, url, spans string
	sha, rootID, agentType, workerID       string
	legID, runID, messageID, createdAt     string
	outcome, code                          string
	heldCall, mintedWith, deliveredIn      string
	exitCode                               sql.NullInt64
	// resultAt is set when the stored body ends with the whole result.
	resultAt sql.NullInt64

	untrusted, truncated, verified bool
	// removed: a tombstone names it. hostMade: the host recorded it itself,
	// so no tool message holds it.
	removed, hostMade bool
}

func (o observation) resolution() string {
	switch {
	case o.messageID != "":
		return resolutionAvailable
	case o.removed:
		return resolutionRemoved
	case o.hostMade, o.heldCall != "":
		return resolutionAvailable
	default:
		return resolutionUnknown
	}
}

// recorded reads the stored results in scope with the message that holds each.
func (r relationReader) recorded(ctx context.Context, req recordrelations.Request, scope Scope) ([]observation, error) {
	where, args := scope.ScopeSQL("er.project_id", "er.session_id", "s.root_session_id")
	pushed, pushedArgs := equalText(req, map[string]string{"handle_id": "er.handle", "session_id": "er.session_id"})
	where, args = append(append(where, "TRUE"), pushed...), append(args, pushedArgs...)
	rows, err := r.db.QueryContext(ctx, `
		WITH recorded AS MATERIALIZED (
			SELECT er.*, COALESCE(json_extract(er.line_ranges,'$.minted_with'), er.handle) AS delivered_as,
				COALESCE(json_extract(er.line_ranges,'$.minted_in'), er.session_id) AS delivered_in, json_extract(er.line_ranges,'$.program') AS program,
				s.root_session_id, s.agent_type, w.id AS worker_id, w.leg_id, w.workflow_run_id AS worker_run_id
			FROM evidence_records er JOIN sessions s ON s.id = er.session_id
			LEFT JOIN workers w ON w.child_session_id = er.session_id
			WHERE `+strings.Join(where, " AND ")+`
		), held AS MATERIALIZED (
			SELECT m.session_id, h.value AS handle, MIN(m.ord), m.id, m.ts, m.workflow_run_id, NULLIF(m.tool_result_json,'') AS result
			FROM messages m, json_each(COALESCE(NULLIF(m.evidence_handles_json,''),'[]')) h
			WHERE m.role = 'tool' AND m.search_visible AND m.session_id IN (SELECT delivered_in FROM recorded)
			GROUP BY m.session_id, h.value
		), program AS MATERIALIZED (
			SELECT json_extract(NULLIF(m.tool_result_json,''),'$.command_program.id') AS program, MIN(m.ord), m.id, m.ts, m.workflow_run_id,
				m.tool_result_json AS result
			FROM messages m JOIN sessions f ON f.id = m.session_id
			WHERE m.role = 'tool' AND m.search_visible AND f.root_session_id IN (SELECT root_session_id FROM recorded WHERE program IS NOT NULL)
			GROUP BY 1
		), projected AS MATERIALIZED (
			SELECT session_id, handle, MAX(tombstoned) AS removed, MIN(CASE WHEN tombstoned THEN ts END) AS ts,
				MAX(CASE WHEN tombstoned THEN 0 ELSE COALESCE(verified,0) END) AS verified
			FROM evidence_index WHERE handle != '' AND session_id IN (SELECT delivered_in FROM recorded)
			GROUP BY session_id, handle
		)
		SELECT r.handle, r.session_id, r.project_id, r.kind, r.fidelity,
			COALESCE(NULLIF(r.source_tool,''), json_extract(COALESCE(held.result,program.result),'$.tool'), ''), r.path, r.url, r.line_ranges,
			r.content_blob_sha256, r.root_id, COALESCE(r.agent_type,''), COALESCE(r.worker_id,''), COALESCE(r.leg_id,''),
			COALESCE(held.workflow_run_id, program.workflow_run_id, r.worker_run_id, ''), COALESCE(held.id, program.id, ''), COALESCE(held.ts, program.ts, p.ts, ''),
			COALESCE(json_extract(COALESCE(held.result,program.result),'$.outcome'),''), COALESCE(json_extract(COALESCE(held.result,program.result),'$.codes[0]'),''),
			json_extract(COALESCE(held.result,program.result),'$.command_program.status_code'),
			r.marks_untrusted, r.truncated, COALESCE(p.removed,0), COALESCE(p.verified,0),
			COALESCE(json_extract(r.line_ranges,'$.held_call'),''), COALESCE(json_extract(r.line_ranges,'$.minted_with'),''), r.delivered_in, json_extract(r.line_ranges,'$.result_at')
		FROM recorded r
		LEFT JOIN held ON held.session_id = r.delivered_in AND held.handle = r.delivered_as
		LEFT JOIN program ON program.program = r.program
		LEFT JOIN projected p ON p.session_id = r.delivered_in AND p.handle = r.delivered_as
		ORDER BY r.session_id, r.ordinal, r.handle`, args...)
	if err != nil {
		return nil, fmt.Errorf("read recorded results: %w", err)
	}
	defer func() { _ = rows.Close() }()
	hostKinds := map[string]bool{}
	for _, kind := range evidence.ActiveBinding().NonToolKinds() {
		hostKinds[kind] = true
	}
	var out []observation
	for rows.Next() {
		var o observation
		if err := rows.Scan(&o.handle, &o.sessionID, &o.projectID, &o.kind, &o.fidelity, &o.tool, &o.path, &o.url, &o.spans,
			&o.sha, &o.rootID, &o.agentType, &o.workerID, &o.legID, &o.runID, &o.messageID, &o.createdAt,
			&o.outcome, &o.code, &o.exitCode, &o.untrusted, &o.truncated, &o.removed, &o.verified,
			&o.heldCall, &o.mintedWith, &o.deliveredIn, &o.resultAt); err != nil {
			return nil, fmt.Errorf("read recorded result: %w", err)
		}
		// A secret exposure marks the session; it is not a result.
		if evidence.RecordMarksSecretExposure(evidence.Record{Handle: o.handle}) {
			continue
		}
		o.hostMade = hostKinds[o.kind] || evidence.IsUntrustedLedgerMarker(o.handle)
		out = append(out, o)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read recorded results: %w", err)
	}
	return r.settledOnly(ctx, out)
}

// bodyWithheld reports a result whose text covers a root this caller cannot see.
func (r relationReader) bodyWithheld(o observation) (bool, error) {
	var payload struct {
		PathRoots map[string]string `json:"path_roots"`
	}
	if err := json.Unmarshal([]byte(o.spans), &payload); err != nil {
		return true, fmt.Errorf("read roots of %s: %w", o.handle, err)
	}
	for _, root := range payload.PathRoots {
		if !r.rootVisible(root) {
			return true, nil
		}
	}
	return !r.rootVisible(o.rootID), nil
}

// readable returns the stored lines of a result this caller may read.
func (r relationReader) readable(o observation) (lines []string, complete bool, err error) {
	if o.resolution() != resolutionAvailable {
		return nil, false, nil
	}
	if withheld, err := r.bodyWithheld(o); withheld || err != nil {
		return nil, false, err
	}
	lines, retained, err := r.recordedLines(o.projectID, o.sha, o.resultAt.Int64)
	whole := o.resultAt.Valid || evidence.Record{SourceTool: o.tool, MintedWith: o.mintedWith, Body: lines, Truncated: o.truncated}.HoldsResult()
	return lines, retained && whole, err
}

func (r relationReader) observations(ctx context.Context, req recordrelations.Request) ([]recordrelations.ObservationsRow, error) {
	widen, _ := req.Equal["scope"].(string)
	recorded, err := r.recorded(ctx, req, r.scope(widen))
	if err != nil {
		return nil, err
	}
	out := make([]recordrelations.ObservationsRow, 0, len(recorded))
	for _, o := range recorded {
		row := o.row()
		if req.Reads("is_current") && row.Resolution == resolutionAvailable {
			if row.IsCurrent, err = r.current(ctx, o); err != nil {
				return nil, err
			}
		}
		if req.Reads("line_count", "complete", "snippet") {
			lines, complete, err := r.readable(o)
			if err != nil {
				return nil, fmt.Errorf("read body of %s: %w", o.handle, err)
			}
			row.LineCount, row.Complete = int64(len(lines)), flag(complete)
			row.Snippet = optional(clampChars(strings.Join(lines[:min(len(lines), SnippetMaxChars)], "\n"), SnippetMaxChars))
		}
		out = append(out, row)
	}
	return out, nil
}

// row states what is known without the body.
func (o observation) row() recordrelations.ObservationsRow {
	row := recordrelations.ObservationsRow{
		HandleId: o.handle, SessionId: o.sessionID, MessageId: optional(o.messageID), WorkerId: optional(o.workerID),
		AgentType: optional(o.agentType), LegId: optional(o.legID), RunId: optional(o.runID), Tool: o.tool, Kind: o.kind,
		RootId: optional(o.rootID), Status: firstNonEmpty(o.outcome, "unknown"), Untrusted: flag(o.untrusted),
		Trust: optional(o.fidelity), Verified: flag(o.verified), Resolution: o.resolution(), CreatedAt: o.createdAt,
	}
	if o.outcome != string(api.ToolResultOutcomeCompleted) {
		row.RejectionCode = optional(o.code)
	}
	if o.exitCode.Valid {
		row.ExitCode = &o.exitCode.Int64
	}
	if row.Resolution != resolutionAvailable {
		return row
	}
	row.Path, row.Url = optional(cleanRecallPath(o.path)), optional(o.url)
	if start, end := parseEvidenceRecordSpan(o.spans); start > 0 {
		first, last := int64(start), int64(end)
		row.Line, row.EndLine = &first, &last
	}
	return row
}

// current reports whether no write to the observed path is recorded since. It
// is nil when there is no path or time to compare.
func (r relationReader) current(ctx context.Context, o observation) (*int64, error) {
	path := cleanRecallPath(o.path)
	if path == "" || o.createdAt == "" {
		return nil, nil
	}
	var changed bool
	if err := r.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM source_effects e
		WHERE e.project_id = ?1 AND e.created_ts > ?2 AND (
			(e.path = ?3 AND (?4 = '' OR e.root_id = ?4)) OR (e.from_path = ?3 AND (?4 = '' OR e.from_root_id = ?4))))`,
		o.projectID, o.createdAt, path, o.rootID).Scan(&changed); err != nil {
		return nil, fmt.Errorf("compare %s with later changes: %w", o.handle, err)
	}
	unchanged := flag(!changed)
	return &unchanged, nil
}

func (r relationReader) observationLines(ctx context.Context, req recordrelations.Request) ([]recordrelations.ObservationLinesRow, []recordrelations.Incomplete, error) {
	widen, _ := req.Equal["scope"].(string)
	recorded, err := r.recorded(ctx, req, r.scope(widen))
	if err != nil {
		return nil, nil, err
	}
	var found []observation
	for _, o := range recorded {
		if r.rootVisible(o.rootID) {
			found = append(found, o)
		}
	}
	if len(found) == 0 {
		return nil, nil, nil
	}
	// Each session numbers its own handles, so one handle can name a result in
	// several of them.
	if len(found) > 1 {
		return nil, nil, &recordrelations.FilterRequiredError{Relation: recordrelations.ObservationLines, Column: "session_id"}
	}
	o := found[0]
	lines, complete, err := r.readable(o)
	if err != nil {
		return nil, nil, fmt.Errorf("read body of %s: %w", o.handle, err)
	}
	var gaps []recordrelations.Incomplete
	if !complete {
		gaps = append(gaps, recordrelations.Incomplete{Reason: recordrelations.ReasonUnrecordedHistory, Subject: o.handle, Count: 1})
	}
	out := make([]recordrelations.ObservationLinesRow, len(lines))
	for i, line := range lines {
		out[i] = recordrelations.ObservationLinesRow{
			HandleId: o.handle, SessionId: o.sessionID, LineNo: int64(i + 1), Text: line, RowUntrusted: o.untrusted,
		}
	}
	return out, gaps, nil
}
