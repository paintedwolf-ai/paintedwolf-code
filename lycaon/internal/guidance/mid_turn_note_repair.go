package guidance

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"sort"
	"strconv"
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

const (
	midTurnRepairPrefix           = "[repair-note:"
	maxMidTurnBoundaryHandles     = 64
	maxMidTurnBoundaryPresentable = 32
)

// MidTurnNoteRepairParseStatus classifies the first standalone non-blank line
// of an assistant response outside outer-literal Markdown.
type MidTurnNoteRepairParseStatus int

const (
	MidTurnNoteRepairNotControl MidTurnNoteRepairParseStatus = iota
	MidTurnNoteRepairValidControl
	MidTurnNoteRepairMalformedControl
)

// MidTurnNoteRepairControl is a classified [repair-note: ...] header and its
// trailing candidate note body.
type MidTurnNoteRepairControl struct {
	Status MidTurnNoteRepairParseStatus
	Token  string
	Body   string
}

// ParseMidTurnNoteRepairControl classifies the first non-blank line of text
// outside outer-literal Markdown zones (fenced code blocks, indented code
// blocks, inline code spans, raw HTML). Any non-literal line starting with
// "[repair-note:" that fails strict standalone token syntax returns
// MidTurnNoteRepairMalformedControl rather than NotControl so it is never
// treated as ordinary output or allowed to dispatch accompanying tool calls.
func ParseMidTurnNoteRepairControl(text string) MidTurnNoteRepairControl {
	if text == "" {
		return MidTurnNoteRepairControl{Status: MidTurnNoteRepairNotControl}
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
		if !strings.HasPrefix(trimmed, midTurnRepairPrefix) {
			return MidTurnNoteRepairControl{Status: MidTurnNoteRepairNotControl}
		}
		// Never treat control text inside literal Markdown as a host control;
		// check only the [repair-note: marker itself so trailing inline code
		// on a malformed control line is still refused.
		markerStart := offset + strings.Index(rawLine, midTurnRepairPrefix)
		markerEnd := markerStart + len(midTurnRepairPrefix)
		if citationmd.InOuterLiteralZone(text, markerStart, markerEnd) {
			return MidTurnNoteRepairControl{Status: MidTurnNoteRepairNotControl}
		}
		if !strings.HasSuffix(trimmed, "]") {
			return MidTurnNoteRepairControl{Status: MidTurnNoteRepairMalformedControl}
		}
		inner := strings.TrimSpace(trimmed[len(midTurnRepairPrefix) : len(trimmed)-1])
		if inner == "" || strings.ContainsAny(inner, " \t\r\n[]`") {
			return MidTurnNoteRepairControl{Status: MidTurnNoteRepairMalformedControl}
		}
		body := ""
		if nextOffset < len(text) {
			body = strings.TrimSpace(text[nextOffset:])
		}
		return MidTurnNoteRepairControl{
			Status: MidTurnNoteRepairValidControl,
			Token:  inner,
			Body:   body,
		}
	}
	return MidTurnNoteRepairControl{Status: MidTurnNoteRepairNotControl}
}

// NormalizeMidTurnNoteRepairBodyDigest computes a deterministic SHA-256 hex
// digest of a submitted repair body so duplicate accepted deliveries can be
// recognized durably even after live evidence eviction.
func NormalizeMidTurnNoteRepairBodyDigest(body string) string {
	normalized := strings.TrimSpace(strings.ReplaceAll(body, "\r\n", "\n"))
	sum := sha256.Sum256([]byte(normalized))
	return hex.EncodeToString(sum[:])
}

// MidTurnEvidenceBoundary is a bounded pre-dispatch evidence boundary snapshot.
// HandleDigests pins at most maxMidTurnBoundaryHandles handles to their exact
// pre-dispatch record digest so neither post-dispatch handles nor in-place
// mutations behind a reused handle can retroactively ground an earlier draft.
type MidTurnEvidenceBoundary struct {
	WatermarkSeq  int               `json:"watermark_seq,omitempty"`
	HandleDigests map[string]string `json:"handle_digests,omitempty"`
	Presentable   []string          `json:"presentable,omitempty"`
}

// MidTurnEvidenceRecordDigest computes a compact 64-bit hex digest of the
// pre-dispatch citable state of one evidence record.
func MidTurnEvidenceRecordDigest(rec evidence.Record) string {
	h := sha256.New()
	writeField := func(k, v string) {
		_, _ = h.Write([]byte(k))
		_, _ = h.Write([]byte{'='})
		_, _ = h.Write([]byte(v))
		_, _ = h.Write([]byte{0})
	}
	writeField("id", rec.RecordID)
	writeField("handle", rec.Handle)
	writeField("kind", rec.Kind)
	writeField("shape", rec.Shape)
	writeField("fidelity", rec.Fidelity)
	writeField("tool", rec.SourceTool)
	writeField("superseded", rec.SupersededBy)
	writeField("survey", strconv.FormatBool(rec.Survey))
	writeField("truncated", strconv.FormatBool(rec.Truncated))
	writeField("path", rec.Path)
	writeField("root", rec.RootID)
	writeField("url", rec.URL)
	writeField("artifact", rec.ArtifactID)
	writeField("custody_seq", strconv.Itoa(rec.CustodySeq()))
	for _, r := range rec.LineRanges {
		writeField("range", strconv.Itoa(r.Start)+"-"+strconv.Itoa(r.End))
	}
	for _, line := range rec.Body {
		writeField("body", line)
	}
	sum := h.Sum(nil)
	return hex.EncodeToString(sum[:8])
}

// CaptureMidTurnEvidenceBoundary serializes a bounded pre-dispatch evidence
// boundary, prioritizing the most recently observed handles up to
// maxMidTurnBoundaryHandles.
func CaptureMidTurnEvidenceBoundary(ev CloseoutEvidence, presentable []string) (string, error) {
	ordered := make([]string, 0, len(ev.Handles))
	watermark := 0
	for h, rec := range ev.Handles {
		if trimmed := strings.TrimSpace(h); trimmed != "" {
			ordered = append(ordered, trimmed)
		}
		if seq := rec.CustodySeq(); seq > watermark {
			watermark = seq
		}
	}
	sort.Slice(ordered, func(i, j int) bool {
		ri, rj := ev.Handles[ordered[i]], ev.Handles[ordered[j]]
		if ri.CustodySeq() != rj.CustodySeq() {
			return ri.CustodySeq() > rj.CustodySeq()
		}
		ki, oi := evidence.ParseHandleOrdinal(ordered[i])
		kj, oj := evidence.ParseHandleOrdinal(ordered[j])
		if oi != oj {
			return oi > oj
		}
		if ki != kj {
			return ki < kj
		}
		return ordered[i] < ordered[j]
	})

	limit := min(len(ordered), maxMidTurnBoundaryHandles)
	digests := make(map[string]string, limit)
	for _, h := range ordered {
		if len(digests) >= maxMidTurnBoundaryHandles {
			break
		}
		trimmed := strings.TrimSpace(h)
		if trimmed == "" {
			continue
		}
		rec, ok := ev.Handles[trimmed]
		if !ok {
			continue
		}
		digests[trimmed] = MidTurnEvidenceRecordDigest(rec)
	}

	pres := make([]string, 0, min(len(presentable), maxMidTurnBoundaryPresentable))
	for _, id := range presentable {
		if trimmed := strings.TrimSpace(id); trimmed != "" {
			pres = append(pres, trimmed)
		}
	}
	sort.Strings(pres)
	if len(pres) > maxMidTurnBoundaryPresentable {
		pres = pres[len(pres)-maxMidTurnBoundaryPresentable:]
	}

	raw, err := json.Marshal(MidTurnEvidenceBoundary{
		WatermarkSeq:  watermark,
		HandleDigests: digests,
		Presentable:   pres,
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

// IntersectCloseoutEvidence restricts live evidence to handles present in the
// pre-dispatch boundary whose record digest still matches the pre-dispatch
// state. Both post-dispatch handles and in-place mutated handles are excluded.
func IntersectCloseoutEvidence(live CloseoutEvidence, boundary MidTurnEvidenceBoundary) CloseoutEvidence {
	records := make([]evidence.Record, 0, len(boundary.HandleDigests))
	kept := make(map[string]struct{}, len(boundary.HandleDigests))
	for h, rec := range live.Handles {
		wantDigest, ok := boundary.HandleDigests[h]
		if !ok || wantDigest == "" {
			continue
		}
		if MidTurnEvidenceRecordDigest(rec) != wantDigest {
			continue
		}
		records = append(records, rec)
		kept[h] = struct{}{}
	}
	var unavailable map[string]struct{}
	for _, h := range live.UnavailableBodyHandles() {
		if _, ok := kept[h]; ok {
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
			if _, ok := kept[h]; ok {
				out.currentHandles[h] = true
			}
		}
	}
	if len(live.handleToolCalls) > 0 {
		out.handleToolCalls = make(map[string]string)
		for h, callID := range live.handleToolCalls {
			if _, ok := kept[h]; ok {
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
		Data:          audit.Data,
	}
}
