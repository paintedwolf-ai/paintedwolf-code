package recall

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/lycaon/lycaon/internal/contentblob"
	"github.com/lycaon/lycaon/internal/runeclamp"
	"github.com/lycaon/lycaon/internal/search"
)

// decorate adds attribution, currency, and — on narrow answers — bodies.
func (s *Service) decorate(ctx context.Context, caller Caller, scope Scope, hits []search.Hit) ([]Hit, []string) {
	return s.decorateWithOptions(ctx, caller, scope, hits, false)
}

// decorateWithOptions adds attribution, currency, and bodies. When fullBodies
// is true (for save_as exports), it attaches complete retained bodies for all
// matching hits, bypassing BodyInlineMaxHits and BodyMaxLines inline caps.
func (s *Service) decorateWithOptions(ctx context.Context, caller Caller, scope Scope, hits []search.Hit, fullBodies bool) ([]Hit, []string) {
	out := make([]Hit, 0, len(hits))
	inline := fullBodies || distinctObservationCount(hits) <= BodyInlineMaxHits
	var issues []string
	for _, h := range hits {
		out = append(out, Hit{
			Handle:    h.Handle,
			HitID:     h.ID,
			Kind:      firstNonEmpty(h.Kind, h.HitKind),
			Tool:      strings.TrimSpace(h.Tool),
			SessionID: h.SessionID,
			Worker:    strings.TrimSpace(h.WorkerName),
			AgentType: h.AgentType,
			LegID:     h.LegID,
			Mine:      strings.TrimSpace(h.SessionID) == strings.TrimSpace(caller.SessionID),
			TS:        h.TS,
			Path:      cleanRecallPath(h.Path),
			Line:      h.Line,
			URL:       h.URL,
			Snippet:   clampChars(h.Snippet, SnippetMaxChars),
			Untrusted: h.Untrusted,
			Trust:     h.Trust,
			Verified:  h.Verified,
			Currency:  CurrencyUnknown,
		})
		record, err := s.recordCoordinates(ctx, h)
		if err != nil {
			issues = append(issues, fmt.Sprintf("%s: load canonical coordinates: %v", h.MessageID, err))
		} else if record != nil {
			out[len(out)-1].sourceMessageID = record.request.MessageID
			if h.SessionID == caller.SessionID {
				out[len(out)-1].Record = record.request
			}
			out[len(out)-1].TS = record.observedAt
		}
	}
	s.enrichFromEvidenceRecords(ctx, out)
	if inline {
		issues = append(issues, s.attachBodies(ctx, hits, out, fullBodies)...)
	}
	s.attachSourceContexts(ctx, hits, out)
	for i := range out {
		if len(out[i].Body) > 0 && !out[i].BodyTruncated {
			out[i].Snippet = ""
		}
	}
	s.attachCurrency(ctx, scope, out)
	return out, issues
}

// attachBodies reads bodies from evidence_records once per distinct observation.
func (s *Service) attachBodies(ctx context.Context, sources []search.Hit, hits []Hit, fullBodies bool) []string {
	primaryIdx := make(map[string]int, len(hits))
	for i := range hits {
		handle := strings.TrimSpace(hits[i].Handle)
		session := strings.TrimSpace(hits[i].SessionID)
		if handle == "" || session == "" {
			continue
		}
		key := session + "\x00" + handle
		prev, exists := primaryIdx[key]
		if !exists || (i < len(sources) && sources[i].Source == search.SourceTool && sources[prev].Source != search.SourceTool) {
			primaryIdx[key] = i
		}
	}
	var issues []string
	for i := range hits {
		handle := strings.TrimSpace(hits[i].Handle)
		session := strings.TrimSpace(hits[i].SessionID)
		if handle == "" || session == "" {
			continue
		}
		if primaryIdx[session+"\x00"+handle] != i {
			continue
		}
		var projectID, sha string
		err := s.db.QueryRowContext(ctx,
			`SELECT project_id, content_blob_sha256 FROM evidence_records WHERE session_id = ? AND handle = ?`,
			session, handle).Scan(&projectID, &sha)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			issues = append(issues, fmt.Sprintf("%s: load recorded body metadata: %v", handle, err))
			continue
		}
		if sha == "" {
			continue
		}
		raw, err := contentblob.Read(contentblob.StoreFor(s.dataDir, projectID), sha)
		if err != nil {
			issues = append(issues, fmt.Sprintf("%s: read recorded body: %v", handle, err))
			continue
		}
		var body []string
		if err := json.Unmarshal(raw, &body); err != nil {
			issues = append(issues, fmt.Sprintf("%s: decode recorded body: %v", handle, err))
			continue
		}
		if !fullBodies && len(body) > BodyMaxLines {
			body = body[:BodyMaxLines]
			hits[i].BodyTruncated = true
		}
		hits[i].Body = body
	}
	return issues
}

// attachCurrency compares path evidence with later source effects.
func (s *Service) attachCurrency(ctx context.Context, scope Scope, hits []Hit) {
	project := strings.TrimSpace(scope.ProjectID)
	if project == "" {
		return
	}
	for i := range hits {
		path := strings.TrimSpace(hits[i].Path)
		observed := strings.TrimSpace(hits[i].TS)
		if path == "" || observed == "" {
			continue
		}
		var op, currentPath, previousPath string
		err := s.db.QueryRowContext(ctx, `
			SELECT e.op, e.path, e.from_path
			FROM source_effects e
			WHERE e.project_id = ? AND (e.path = ? OR e.from_path = ?) AND e.created_ts > ?
			ORDER BY e.ordinal DESC LIMIT 1
		`, project, path, path, observed).Scan(&op, &currentPath, &previousPath)
		switch {
		case errors.Is(err, sql.ErrNoRows):
			hits[i].Currency = CurrencyUnchanged
		case err != nil:
			hits[i].Currency = CurrencyUnknown
		case strings.EqualFold(strings.TrimSpace(op), "delete"),
			strings.EqualFold(strings.TrimSpace(op), "rename") &&
				previousPath == path && currentPath != path:
			hits[i].Currency = CurrencyPathGone
		default:
			hits[i].Currency = CurrencyChanged
		}
	}
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if v = strings.TrimSpace(v); v != "" {
			return v
		}
	}
	return ""
}

func clampChars(s string, max int) string {
	s = strings.TrimSpace(s)
	if len([]rune(s)) <= max {
		return s
	}
	return runeclamp.Clamp(s, max)
}
