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
	handle, sessionID, rootSessionID, projectID string
	kind, shape, fidelity, tool, path, url      string
	sha, rootID, agentType, workerID            string
	legID, runID, messageID, createdAt          string
	outcome, code, supersededBy                 string
	line, endLine                               int64
	exitCode                                    sql.NullInt64
	details                                     recordDetails

	untrusted, truncated, verified bool
	// removed: a tombstone names it. hostMade: the host recorded it itself,
	// so no tool message holds it.
	removed, hostMade bool
	// withheld: the body covers a folder this caller does not see.
	withheld bool
}

// recordDetails is what a stored result says beside its columns.
type recordDetails struct {
	PathsTouched []string          `json:"paths_touched"`
	PathRoots    map[string]string `json:"path_roots"`
	MintedWith   string            `json:"minted_with"`
	MintedIn     string            `json:"minted_in"`
	Program      string            `json:"program"`
	RecordedAt     string                   `json:"recorded_at"`
	SourceDelivery *evidence.SourceDelivery `json:"source_delivery"`
}

func (o observation) resolution() string {
	switch {
	case o.messageID != "":
		return resolutionAvailable
	case o.removed:
		return resolutionRemoved
	case o.hostMade:
		return resolutionAvailable
	default:
		return resolutionUnknown
	}
}

// recorded reads the stored results in scope with the message that holds each.
// Their recorded paths are cut down to what this caller sees, and a result that
// names hidden folders only is left out.
func (r relationReader) recorded(ctx context.Context, req recordrelations.Request, scope Scope) ([]observation, error) {
	out, err := r.storedResults(ctx, req, scope)
	if err != nil {
		return nil, err
	}
	err = r.work.use(ctx, func(facts *statementFacts) error {
		kept := out[:0]
		for _, o := range out {
			seen, err := r.see(ctx, facts, &o)
			if err != nil {
				return err
			}
			if !seen {
				continue
			}
			if err := facts.settle(ctx, r.db, &o); err != nil {
				return err
			}
			kept = append(kept, o)
		}
		out = kept
		return nil
	})
	return out, err
}

func (r relationReader) storedResults(ctx context.Context, req recordrelations.Request, scope Scope) ([]observation, error) {
	where, args := scope.ScopeSQL("er.project_id", "er.session_id", "s.root_session_id")
	pushed, pushedArgs := equalText(req, map[string]string{"handle_id": "er.handle", "session_id": "er.session_id"})
	where, args = append(append(where, "TRUE"), pushed...), append(args, pushedArgs...)
	rows, err := r.db.QueryContext(ctx, `
		SELECT er.handle, er.session_id, er.project_id, er.kind, COALESCE(er.shape,''), er.fidelity, er.source_tool, er.path, er.url, er.line_ranges,
			er.content_blob_sha256, er.root_id, s.root_session_id, COALESCE(s.agent_type,''), COALESCE(w.id,''), COALESCE(w.leg_id,''),
			COALESCE(w.workflow_run_id,''), COALESCE(er.superseded_by,''), er.marks_untrusted, er.truncated
		FROM evidence_records er JOIN sessions s ON s.id = er.session_id
		LEFT JOIN workers w ON w.child_session_id = er.session_id
		WHERE `+strings.Join(where, " AND ")+`
		ORDER BY er.session_id, er.ordinal, er.handle`, args...)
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
		var details string
		if err := rows.Scan(&o.handle, &o.sessionID, &o.projectID, &o.kind, &o.shape, &o.fidelity, &o.tool, &o.path, &o.url, &details,
			&o.sha, &o.rootID, &o.rootSessionID, &o.agentType, &o.workerID, &o.legID, &o.runID, &o.supersededBy, &o.untrusted, &o.truncated); err != nil {
			return nil, fmt.Errorf("read recorded result: %w", err)
		}
		// A secret exposure marks the session; it is not a result.
		if evidence.RecordMarksSecretExposure(evidence.Record{Handle: o.handle}) {
			continue
		}
		if err := json.Unmarshal([]byte(details), &o.details); err != nil {
			return nil, fmt.Errorf("read details of %s: %w", o.handle, err)
		}
		if start, end := parseEvidenceRecordSpan(details); start > 0 {
			o.line, o.endLine = int64(start), int64(end)
		}
		o.hostMade = hostKinds[o.kind] || evidence.IsUntrustedLedgerMarker(o.handle)
		out = append(out, o)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read recorded results: %w", err)
	}
	return out, nil
}

// readable returns the lines of a result this caller may read.
func (r relationReader) readable(o observation) (lines []evidence.RecordedLine, complete bool, err error) {
	if o.withheld || o.resolution() != resolutionAvailable {
		return nil, false, nil
	}
	body, retained, err := r.storedBody(o.projectID, o.sha)
	if err != nil || !retained {
		return nil, false, err
	}
	lines, complete = evidence.Record{
		SourceTool: o.tool, Origin: evidence.Origin{Handle: o.details.MintedWith}, Body: body, Truncated: o.truncated,
	}.RecordedLines()
	return lines, complete, nil
}

func (r relationReader) observations(ctx context.Context, req recordrelations.Request) ([]recordrelations.ObservationsRow, []recordrelations.Incomplete, error) {
	recorded, err := r.recorded(ctx, req, r.scope(recordrelations.Observations, req))
	if err != nil {
		return nil, nil, err
	}
	timeless := int64(0)
	out := make([]recordrelations.ObservationsRow, 0, len(recorded))
	for _, o := range recorded {
		row := o.row()
		if req.Reads("source_state") {
			state, err := r.sourceState(ctx, o)
			if err != nil {
				return nil, nil, fmt.Errorf("read source of %s: %w", o.handle, err)
			}
			row.SourceState = optional(string(state))
		}
		if req.Reads("line_count", "complete", "snippet") {
			lines, complete, err := r.readable(o)
			if err != nil {
				return nil, nil, fmt.Errorf("read body of %s: %w", o.handle, err)
			}
			row.LineCount, row.Complete = int64(len(lines)), flag(complete)
			row.Snippet = optional(snippetOf(lines))
		}
		if row.CreatedAt == nil {
			timeless++
		}
		out = append(out, row)
	}
	// A comparison with an unknown time drops the row, so the statement says so.
	if timeless > 0 && req.Reads("created_at") {
		return out, []recordrelations.Incomplete{{Reason: recordrelations.ReasonUnrecordedHistory, Subject: "created_at", Count: timeless}}, nil
	}
	return out, nil, nil
}

// row states what is known without the body.
func (o observation) row() recordrelations.ObservationsRow {
	row := recordrelations.ObservationsRow{
		HandleId: o.handle, SessionId: o.sessionID, MessageId: optional(o.messageID), WorkerId: optional(o.workerID),
		AgentType: optional(o.agentType), LegId: optional(o.legID), RunId: optional(o.runID), Tool: o.tool, Kind: o.kind, Shape: optional(o.shape),
		RootId: optional(o.rootID), Status: firstNonEmpty(o.outcome, "unknown"), Untrusted: flag(o.untrusted),
		Trust: optional(o.fidelity), Verified: flag(o.verified), Resolution: o.resolution(), CreatedAt: optional(o.createdAt),
		SupersededBy: optional(o.supersededBy),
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
	if o.line > 0 {
		row.Line, row.EndLine = &o.line, &o.endLine
	}
	return row
}

// snippetOf starts with the first lines. Every line has at least its break, so
// no more lines than characters are needed.
func snippetOf(lines []evidence.RecordedLine) string {
	var text strings.Builder
	for _, line := range lines[:min(len(lines), SnippetMaxChars)] {
		text.WriteString(line.Text + "\n")
	}
	return clampChars(strings.TrimSuffix(text.String(), "\n"), SnippetMaxChars)
}

func (r relationReader) observationLines(ctx context.Context, req recordrelations.Request) ([]recordrelations.ObservationLinesRow, []recordrelations.Incomplete, error) {
	found, err := r.recorded(ctx, req, r.scope(recordrelations.ObservationLines, req))
	if err != nil || len(found) == 0 {
		return nil, nil, err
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
			HandleId: o.handle, SessionId: o.sessionID, LineNo: line.Number, Stream: optional(line.Stream), Text: line.Text, RowUntrusted: o.untrusted,
		}
	}
	return out, gaps, nil
}
