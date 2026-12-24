package evidence

import (
	"encoding/json"
	"strings"

	"github.com/lycaon/lycaon/internal/hostmarker"
)

type readWireResponse struct {
	Mode string `json:"mode"`
}

// ReadEvidenceSurvey decides survey-grade capture for a read tool result.
func ReadEvidenceSurvey(args map[string]any, content string) bool {
	if readArgsExpressedScope(args) {
		return false
	}
	var wire readWireResponse
	if err := json.Unmarshal([]byte(stripToolHostSuffix(content)), &wire); err != nil {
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
