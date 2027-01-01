package recall

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"slices"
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
	outcome, code                               string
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
	PathsTouched []string            `json:"paths_touched"`
	PathRoots    map[string][]string `json:"path_roots"`
	MintedWith   string              `json:"minted_with"`
	MintedIn     string              `json:"minted_in"`
	Program      string              `json:"program"`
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
// Their recorded paths are cut down to what this caller sees. A result that
// names hidden folders only is left out, and hidden says that there was one.
func (r relationReader) recorded(ctx context.Context, req recordrelations.Request, scope Scope) (out []observation, hidden bool, err error) {
	if out, err = r.storedResults(ctx, req, scope); err != nil {
		return nil, false, err
	}
	err = r.work.use(ctx, func(facts *statementFacts) error {
		kept := out[:0]
		for _, o := range out {
			seen, err := r.see(ctx, facts, &o)
			if err != nil {
				return err
			}
			if !seen {
				hidden = true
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
	return out, hidden, err
}

// withheld is the gap of an answer that lacks what this caller may not see. It
// never says what or how much.
func withheld(rel recordrelations.Name) recordrelations.Incomplete {
	return recordrelations.Incomplete{Reason: recordrelations.ReasonWithheld, Subject: string(rel), Count: 1}
}

func (r relationReader) storedResults(ctx context.Context, req recordrelations.Request, scope Scope) ([]observation, error) {
	where, args := scope.ScopeSQL("er.project_id", "er.session_id", "s.root_session_id")
	pushed, pushedArgs := equalText(req, map[string]string{"handle_id": "er.handle", "session_id": "er.session_id"})
	where, args = append(append(where, "TRUE"), pushed...), append(args, pushedArgs...)
	rows, err := r.db.QueryContext(ctx, `
		SELECT er.handle, er.session_id, er.project_id, er.kind, COALESCE(er.shape,''), er.fidelity, er.source_tool, er.path, er.url, er.line_ranges,
			er.content_blob_sha256, er.root_id, s.root_session_id, COALESCE(s.agent_type,''), COALESCE(w.id,''), COALESCE(w.leg_id,''),
			COALESCE(w.workflow_run_id,''), er.marks_untrusted, er.truncated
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
			&o.sha, &o.rootID, &o.rootSessionID, &o.agentType, &o.workerID, &o.legID, &o.runID, &o.untrusted, &o.truncated); err != nil {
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
	recorded, hidden, err := r.recorded(ctx, req, r.scope(recordrelations.Observations, req))
	if err != nil {
		return nil, nil, err
	}
	out := make([]recordrelations.ObservationsRow, 0, len(recorded))
	for _, o := range recorded {
		row := o.row()
		if req.Reads("line_count", "complete", "snippet") {
			lines, complete, err := r.readable(o)
			if err != nil {
				return nil, nil, fmt.Errorf("read body of %s: %w", o.handle, err)
			}
			row.LineCount, row.Complete = int64(len(lines)), flag(complete)
			row.Snippet = optional(snippetOf(lines))
			hidden = hidden || o.withheld
		}
		out = append(out, row)
	}
	if hidden {
		return out, []recordrelations.Incomplete{withheld(recordrelations.Observations)}, nil
	}
	return out, nil, nil
}

// row states what is known without the body.
func (o observation) row() recordrelations.ObservationsRow {
	row := recordrelations.ObservationsRow{
		HandleId: o.handle, SessionId: o.sessionID, MessageId: optional(o.messageID), WorkerId: optional(o.workerID),
		AgentType: optional(o.agentType), LegId: optional(o.legID), RunId: optional(o.runID), Tool: o.tool, Kind: o.kind, Shape: optional(o.shape),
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
	found, hidden, err := r.recorded(ctx, req, r.scope(recordrelations.ObservationLines, req))
	if err != nil {
		return nil, nil, err
	}
	var gaps []recordrelations.Incomplete
	if hidden || slices.ContainsFunc(found, func(o observation) bool { return o.withheld }) {
		gaps = append(gaps, withheld(recordrelations.ObservationLines))
	}
	// Each session numbers its own handles, so one handle can name a result in
	// several of them. A query that reads the session tells their lines apart, and
	// gets the caller's own first.
	if len(found) > 1 && !req.Reads("session_id") {
		return nil, nil, &recordrelations.FilterRequiredError{Relation: recordrelations.ObservationLines, Column: "session_id"}
	}
	slices.SortStableFunc(found, func(a, b observation) int {
		return cmp.Compare(flag(b.sessionID == r.caller.Topology.SessionID), flag(a.sessionID == r.caller.Topology.SessionID))
	})
	var out []recordrelations.ObservationLinesRow
	for _, o := range found {
		lines, complete, err := r.readable(o)
		if err != nil {
			return nil, nil, fmt.Errorf("read body of %s: %w", o.handle, err)
		}
		if !complete && !o.withheld {
			gaps = append(gaps, recordrelations.Incomplete{Reason: recordrelations.ReasonUnrecordedHistory, Subject: o.handle, Count: 1})
		}
		for _, line := range lines {
			out = append(out, recordrelations.ObservationLinesRow{
				HandleId: o.handle, SessionId: o.sessionID, LineNo: line.Number, Stream: optional(line.Stream), Text: line.Text, RowUntrusted: o.untrusted,
			})
		}
	}
	return out, gaps, nil
}
