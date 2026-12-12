package guidance

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"github.com/lycaon/lycaon/internal/citationmd"
	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/pkg/api"
)

// OAR codes for the citation-only mid-turn note repair response boundary.
const (
	MidTurnNoteRepairInvalidCode   = "MID_TURN_NOTE_REPAIR_INVALID"
	MidTurnNoteRepairStaleCode     = "MID_TURN_NOTE_REPAIR_STALE"
	MidTurnNoteRepairPublishedCode = "MID_TURN_NOTE_REPAIR_PUBLISHED"
)

const midTurnRepairPrefix = "[repair-note:"

// MidTurnNoteRepairControl is a parsed [repair-note: <token>] control header
// and its trailing candidate note body.
type MidTurnNoteRepairControl struct {
	Token string
	Body  string
}

// ParseMidTurnNoteRepairControl recognizes a standalone [repair-note: <token>]
// on the first non-blank line of text, strictly outside outer literal Markdown
// zones (fenced code blocks, indented code blocks, inline code spans, HTML).
func ParseMidTurnNoteRepairControl(text string) (MidTurnNoteRepairControl, bool) {
	if text == "" {
		return MidTurnNoteRepairControl{}, false
	}
	offset := 0
	for offset < len(text) {
		lineEnd := len(text)
		nextOffset := len(text)
		if idx := strings.IndexByte(text[offset:], '\n'); idx >= 0 {
			lineEnd = offset + idx
			nextOffset = lineEnd + 1
		}
		rawLine := text[offset:lineEnd]
		trimmed := strings.TrimSpace(rawLine)
		if trimmed == "" {
			offset = nextOffset
			continue
		}
		if !strings.HasPrefix(trimmed, midTurnRepairPrefix) || !strings.HasSuffix(trimmed, "]") {
			return MidTurnNoteRepairControl{}, false
		}
		// Never treat control text inside literal Markdown as a host control.
		if citationmd.InOuterLiteralZone(text, offset, lineEnd) {
			return MidTurnNoteRepairControl{}, false
		}
		inner := strings.TrimSpace(trimmed[len(midTurnRepairPrefix) : len(trimmed)-1])
		if inner == "" || strings.ContainsAny(inner, " \t\r\n[]") {
			return MidTurnNoteRepairControl{}, false
		}
		body := ""
		if nextOffset < len(text) {
			body = strings.TrimSpace(text[nextOffset:])
		}
		return MidTurnNoteRepairControl{Token: inner, Body: body}, true
	}
	return MidTurnNoteRepairControl{}, false
}

// MidTurnEvidenceBoundary snapshots the pre-dispatch citable evidence boundary
// of a withheld mid-turn draft so post-dispatch tool results can never
// retroactively ground the draft.
type MidTurnEvidenceBoundary struct {
	Handles     []string `json:"handles"`
	Presentable []string `json:"presentable,omitempty"`
}

// CaptureMidTurnEvidenceBoundary serializes the pre-dispatch evidence boundary.
func CaptureMidTurnEvidenceBoundary(ev CloseoutEvidence, presentable []string) (string, error) {
	handles := make([]string, 0, len(ev.Handles))
	for h := range ev.Handles {
		if trimmed := strings.TrimSpace(h); trimmed != "" {
			handles = append(handles, trimmed)
		}
	}
	sort.Strings(handles)

	pres := make([]string, 0, len(presentable))
	for _, id := range presentable {
		if trimmed := strings.TrimSpace(id); trimmed != "" {
			pres = append(pres, trimmed)
		}
	}
	sort.Strings(pres)

	raw, err := json.Marshal(MidTurnEvidenceBoundary{
		Handles:     handles,
		Presentable: pres,
	})
	if err != nil {
		return "", fmt.Errorf("marshal mid-turn evidence boundary: %w", err)
	}
	return string(raw), nil
}

// ParseMidTurnEvidenceBoundary deserializes a stored pre-dispatch boundary.
func ParseMidTurnEvidenceBoundary(raw string) (MidTurnEvidenceBoundary, error) {
	var b MidTurnEvidenceBoundary
	if strings.TrimSpace(raw) == "" {
		return b, nil
	}
	if err := json.Unmarshal([]byte(raw), &b); err != nil {
		return MidTurnEvidenceBoundary{}, fmt.Errorf("unmarshal mid-turn evidence boundary: %w", err)
	}
	return b, nil
}

// IntersectCloseoutEvidence restricts live evidence to the recorded
// pre-dispatch boundary, preserving body-unavailability flags for kept handles.
func IntersectCloseoutEvidence(live CloseoutEvidence, boundary MidTurnEvidenceBoundary) CloseoutEvidence {
	allowed := make(map[string]struct{}, len(boundary.Handles))
	for _, h := range boundary.Handles {
		if trimmed := strings.TrimSpace(h); trimmed != "" {
			allowed[trimmed] = struct{}{}
		}
	}
	records := make([]evidence.Record, 0, len(allowed))
	for h, rec := range live.Handles {
		if _, ok := allowed[h]; ok {
			records = append(records, rec)
		}
	}
	var unavailable map[string]struct{}
	for _, h := range live.UnavailableBodyHandles() {
		if _, ok := allowed[h]; ok {
			if unavailable == nil {
				unavailable = make(map[string]struct{})
			}
			unavailable[h] = struct{}{}
		}
	}
	out := CloseoutEvidence{
		Ledger:          evidence.AssembleLedgerWithUnavailable(records, unavailable),
		LegObservations: live.LegObservations,
	}
	if len(live.currentHandles) > 0 {
		out.currentHandles = make(map[string]bool)
		for h := range live.currentHandles {
			if _, ok := allowed[h]; ok {
				out.currentHandles[h] = true
			}
		}
	}
	if len(live.handleToolCalls) > 0 {
		out.handleToolCalls = make(map[string]string)
		for h, callID := range live.handleToolCalls {
			if _, ok := allowed[h]; ok {
				out.handleToolCalls[h] = callID
			}
		}
	}
	return out
}

// IntersectPresentableArtifacts restricts live presentable artifact IDs to
// those presentable before dispatch.
func IntersectPresentableArtifacts(live []string, boundary MidTurnEvidenceBoundary) []string {
	if len(live) == 0 || len(boundary.Presentable) == 0 {
		return nil
	}
	allowed := make(map[string]struct{}, len(boundary.Presentable))
	for _, id := range boundary.Presentable {
		allowed[strings.ToLower(strings.TrimSpace(id))] = struct{}{}
	}
	var out []string
	for _, id := range live {
		if _, ok := allowed[strings.ToLower(strings.TrimSpace(id))]; ok {
			out = append(out, id)
		}
	}
	return out
}

// MidTurnNoteRepairValidationInput holds all facts needed to validate a
// citation-only repair body against its withheld draft and pre-dispatch boundary.
type MidTurnNoteRepairValidationInput struct {
	OriginalText    string
	CandidateBody   string
	Roots           evidence.CitationRoots
	SurfaceID       string
	LiveEvidence    CloseoutEvidence
	LivePresentable []string
	Boundary        MidTurnEvidenceBoundary
}

// MidTurnNoteRepairValidation is the outcome of validating a citation-only repair.
type MidTurnNoteRepairValidation struct {
	Valid         bool
	Reason        string
	Content       string
	ContentSHA256 string
	Grounding     *api.CitationGrounding
	ArtifactIDs   []string
	Data          map[string]any
}

// ValidateMidTurnNoteRepair checks that CandidateBody preserves the original
// narrative after removing citation nodes and grounds every citation in the
// intersection of live evidence and the pre-dispatch evidence boundary.
func ValidateMidTurnNoteRepair(in MidTurnNoteRepairValidationInput) MidTurnNoteRepairValidation {
	if strings.TrimSpace(in.CandidateBody) == "" {
		return MidTurnNoteRepairValidation{Reason: "empty_body"}
	}
	boundedEv := IntersectCloseoutEvidence(in.LiveEvidence, in.Boundary)
	boundedPresentable := IntersectPresentableArtifacts(in.LivePresentable, in.Boundary)

	audit := AuditMidTurnNote(MidTurnNoteInput{
		Text:              in.CandidateBody,
		Roots:             in.Roots,
		SurfaceID:         in.SurfaceID,
		Evidence:          boundedEv,
		Presentable:       boundedPresentable,
		CitationsRequired: true,
	})
	if audit.Outcome != MidTurnPublish {
		reason := audit.Code
		if reason == "" {
			reason = "citation_rejected"
		}
		return MidTurnNoteRepairValidation{Reason: reason, Data: audit.Data}
	}

	opts := DraftParseOptions(in.Roots, boundedEv.Ledger)
	origDraft := ParseCloseoutDraft(in.OriginalText, opts)
	candDraft := ParseCloseoutDraft(in.CandidateBody, opts)
	origNarrative := citationmd.Narrative(origDraft.Parsed)
	candNarrative := citationmd.Narrative(candDraft.Parsed)
	if origNarrative == "" || origNarrative != candNarrative {
		return MidTurnNoteRepairValidation{Reason: "narrative_changed"}
	}

	sum := sha256.Sum256([]byte(audit.Content))
	return MidTurnNoteRepairValidation{
		Valid:         true,
		Content:       audit.Content,
		ContentSHA256: hex.EncodeToString(sum[:]),
		Grounding:     audit.Grounding,
		ArtifactIDs:   audit.ArtifactIDs,
	}
}
