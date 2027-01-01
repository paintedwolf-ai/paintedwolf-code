package evidence

import (
	"encoding/json"
	"strings"

	"github.com/lycaon/lycaon/internal/hostmarker"
)

type readWireHighlight struct {
	Handle  string `json:"handle,omitempty"`
	Path    string `json:"path"`
	Line    int    `json:"line"`
	Content string `json:"content"`
}

type readWireResponse struct {
	Mode       string              `json:"mode"`
	Highlights []readWireHighlight `json:"highlights"`
}

// ReadEvidenceSurvey decides survey-grade capture for a read tool result.
func ReadEvidenceSurvey(args map[string]any, content string) bool {
	if readArgsExpressedScope(args) {
		return false
	}
	var wire readWireResponse
	if err := json.Unmarshal([]byte(content), &wire); err != nil {
		return ActiveBinding().IsSurveyKind("read")
	}
	if strings.EqualFold(strings.TrimSpace(wire.Mode), "outline") {
		return true
	}
	return false
}

func readArgsExpressedScope(args map[string]any) bool {
	if strings.TrimSpace(stringArg(args, "symbol")) != "" {
		return true
	}
	if raw, ok := args["ranges"].([]any); ok && len(raw) > 0 {
		return true
	}
	if _, ok := args["offset"]; ok {
		return true
	}
	if _, ok := args["limit"]; ok {
		return true
	}
	if strings.EqualFold(strings.TrimSpace(stringArg(args, "mode")), "content") {
		return true
	}
	return false
}

// ReadHighlightRecords builds non-survey highlight records from a read JSON payload.
func ReadHighlightRecords(roots CitationRoots, content string) []Record {
	return highlightRecords(roots, "read", content)
}

func highlightRecords(roots CitationRoots, sourceTool, content string) []Record {
	var wire readWireResponse
	if err := json.Unmarshal([]byte(content), &wire); err != nil {
		return nil
	}
	if len(wire.Highlights) == 0 {
		return nil
	}
	binding := ActiveBinding()
	var out []Record
	for idx, h := range wire.Highlights {
		path := strings.TrimSpace(h.Path)
		excerpt := strings.TrimSpace(h.Content)
		if path == "" || h.Line <= 0 || excerpt == "" {
			continue
		}
		kind := binding.ToolKind(sourceTool)
		rec := Record{
			Kind:       kind,
			Shape:      binding.ShapeForToolKind(sourceTool, kind),
			SourceTool: sourceTool,
			Survey:     false,
			Path:       path,
			LineRanges: []LineRange{{Start: h.Line, End: h.Line}},
			Body:       []string{excerpt},
			Fidelity:   FidelityStructured,
		}
		rec.setSourceRowIndex(idx)
		if id := ResolvePathIdentity(roots, path); id.ScopeRel != "" {
			rec.Path = id.ScopeRel
			rec.RootID = id.RootID
		}
		out = append(out, rec)
	}
	return out
}

func validWireRow(m map[string]any, excerptField string) bool {
	path, _ := m["path"].(string)
	excerpt, _ := m[excerptField].(string)
	line, ok := m["line"].(float64)
	return strings.TrimSpace(path) != "" && ok && line > 0 && strings.TrimSpace(excerpt) != ""
}

// PatchReadHighlightRecords rewrites highlight JSON using each record's original row position.
func PatchReadHighlightRecords(content string, records []Record) (string, error) {
	prefix, body, suffix := splitToolPayloadEnvelope(content)
	var wire map[string]any
	if err := json.Unmarshal([]byte(body), &wire); err != nil {
		return content, err
	}
	raw, ok := wire["highlights"].([]any)
	if !ok || len(raw) == 0 {
		return content, nil
	}
	byPos := make(map[int]string, len(records))
	var fallback []string
	for _, rec := range records {
		h := strings.TrimSpace(rec.Handle)
		if h == "" {
			continue
		}
		if idx, hasPos := rec.SourceRowIndex(); hasPos {
			byPos[idx] = h
		} else {
			fallback = append(fallback, h)
		}
	}
	if len(byPos) == 0 && len(fallback) > 0 {
		return PatchReadHighlightHandles(content, fallback)
	}
	for idx, h := range byPos {
		if idx < 0 || idx >= len(raw) {
			continue
		}
		m, ok := raw[idx].(map[string]any)
		if !ok {
			continue
		}
		m["handle"] = h
		raw[idx] = m
	}
	wire["highlights"] = raw
	out, err := json.Marshal(wire)
	if err != nil {
		return content, err
	}
	return prefix + string(out) + suffix, nil
}

// PatchReadHighlightHandles rewrites read JSON with minted highlight handles.
// Host feedback banners (>>> Tool feedback…) and handle prefixes are preserved.
func PatchReadHighlightHandles(content string, handles []string) (string, error) {
	prefix, body, suffix := splitToolPayloadEnvelope(content)
	var wire map[string]any
	if err := json.Unmarshal([]byte(body), &wire); err != nil {
		return content, err
	}
	raw, ok := wire["highlights"].([]any)
	if !ok || len(raw) == 0 {
		return content, nil
	}
	hi := 0
	for i, item := range raw {
		m, ok := item.(map[string]any)
		if !ok || !validWireRow(m, "content") {
			continue
		}
		if hi >= len(handles) {
			break
		}
		if strings.TrimSpace(handles[hi]) == "" {
			hi++
			continue
		}
		m["handle"] = handles[hi]
		raw[i] = m
		hi++
	}
	wire["highlights"] = raw
	out, err := json.Marshal(wire)
	if err != nil {
		return content, err
	}
	return prefix + string(out) + suffix, nil
}

// ListHighlightRecords builds non-survey highlight records from list_dir JSON.
func ListHighlightRecords(roots CitationRoots, content string) []Record {
	return highlightRecords(roots, "list_dir", content)
}

// GrepHighlightRecords builds non-survey highlight records from grep JSON.
func GrepHighlightRecords(roots CitationRoots, content string) []Record {
	return highlightRecords(roots, "grep", content)
}

// FindHighlightRecords builds non-survey highlight records from find JSON.
func FindHighlightRecords(roots CitationRoots, content string) []Record {
	return highlightRecords(roots, "find", content)
}

type summarizeWireAnchor struct {
	Handle  string `json:"handle,omitempty"`
	Path    string `json:"path"`
	Line    int    `json:"line"`
	Excerpt string `json:"excerpt"`
}

// ExtractEmbeddedHandles returns child evidence handles stamped inside a host-enveloped tool JSON payload.
func ExtractEmbeddedHandles(content string, parentHandles ...string) []string {
	prefix, body, _, ok := hostmarker.SplitToolJSONBody(content)
	if !ok {
		return nil
	}
	parentHandle := leadingEnvelopeHandle(prefix)
	if parentHandle == "" {
		return nil
	}
	if len(parentHandles) > 0 && !containsHandle(parentHandles, parentHandle) {
		return nil
	}
	parentKind, parentOrd := ParseHandleOrdinal(parentHandle)
	if parentOrd <= 0 {
		return nil
	}
	parentScope := handleScopePrefix(parentHandle)
	obj, ok := jsonToolPayload(body)
	if !ok {
		return nil
	}
	var out []string
	seen := make(map[string]struct{})
	add := func(raw any) {
		h, _ := raw.(string)
		h = strings.TrimSpace(h)
		if !validEmbeddedChildHandle(parentKind, parentOrd, parentScope, h) {
			return
		}
		if _, ok := seen[h]; ok {
			return
		}
		seen[h] = struct{}{}
		out = append(out, h)
	}
	addItems := func(raw any, field string) {
		items, ok := raw.([]any)
		if !ok {
			return
		}
		for _, item := range items {
			switch v := item.(type) {
			case map[string]any:
				add(v[field])
			case string:
				if field == "" {
					add(v)
				}
			}
		}
	}
	switch parentKind {
	case "summarize":
		addItems(obj["anchors"], "handle")
		addItems(obj["highlight_handles"], "")
		if pack, ok := obj["pack"].(map[string]any); ok {
			addItems(pack["substance"], "handle")
			addItems(pack["call_sites"], "handle")
			addItems(pack["skeleton"], "handle")
		}
	case "page":
		addItems(obj["frames"], "evidence_handle")
	case "read", "list", "grep", "find":
		addItems(obj["highlights"], "handle")
	}
	return out
}

func leadingEnvelopeHandle(prefix string) string {
	rest := strings.TrimSpace(prefix)
	if strings.HasPrefix(rest, hostmarker.CompactionBannerOpen) {
		end := strings.Index(rest, hostmarker.CompactionBannerClose)
		if end < 0 {
			return ""
		}
		rest = strings.TrimSpace(rest[end+len(hostmarker.CompactionBannerClose):])
		if strings.HasPrefix(rest, hostmarker.VerbatimHeadTail) {
			rest = strings.TrimSpace(strings.TrimPrefix(rest, hostmarker.VerbatimHeadTail))
		}
	}
	var last string
	for {
		tag, after := hostmarker.SplitEvidenceHandleTag(rest)
		if tag == "" {
			break
		}
		last = hostmarker.EvidenceTagHandle(tag)
		rest = strings.TrimSpace(after)
	}
	return last
}

func containsHandle(handles []string, want string) bool {
	for _, h := range handles {
		if strings.TrimSpace(h) == want {
			return true
		}
	}
	return false
}

func handleScopePrefix(handle string) string {
	handle = strings.TrimSpace(handle)
	hash := strings.IndexByte(handle, '#')
	if hash < 0 {
		return ""
	}
	if sep := strings.LastIndexByte(handle[:hash], ':'); sep >= 0 {
		return handle[:sep+1]
	}
	return ""
}

func validEmbeddedChildHandle(parentKind string, parentOrd int, parentScope, child string) bool {
	if child == "" || handleScopePrefix(child) != parentScope {
		return false
	}
	childKind, childOrd := ParseHandleOrdinal(child)
	if childKind != parentKind || childOrd <= 0 {
		return false
	}
	switch parentKind {
	case "summarize", "page":
		return childOrd < parentOrd
	case "read", "list", "grep", "find":
		return childOrd > parentOrd
	default:
		return false
	}
}

// splitToolPayloadEnvelope preserves markers around a patched JSON body.
func splitToolPayloadEnvelope(content string) (prefix, body, suffix string) {
	if p, b, s, ok := hostmarker.SplitToolJSONBody(content); ok {
		return p, b, s
	}
	return "", content, ""
}
