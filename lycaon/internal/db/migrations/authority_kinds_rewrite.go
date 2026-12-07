package migrations

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
)

var retiredAuthorityDeltaFields = []string{
	"action_digest",
	"connect_ports",
	"control_plane_access",
	"direct_ip_lease",
	"execution_id",
	"granted_path",
	"listen_ports",
	"read_paths",
	"session_id",
	"sockets",
	"tool_call_id",
	"write_roots",
}

func isValidAuthorityKind(kind string) bool {
	switch kind {
	case "current_action", "grant", "ask_quiet", "trust_destination":
		return true
	default:
		return false
	}
}

func rewriteAuthorityKindsDeltaJSON(raw []byte) ([]map[string]any, bool, error) {
	var m map[string]any
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if err := dec.Decode(&m); err != nil || m == nil {
		return nil, false, fmt.Errorf("delta must be a JSON object")
	}
	return rewriteAuthorityKindsDeltaMap(m, false)
}

func rewriteAuthorityKindsDeltaMap(d map[string]any, native bool) ([]map[string]any, bool, error) {
	kind, _ := d["kind"].(string)
	var expanded []map[string]any
	changed := false

	switch kind {
	case "write_root_chat", "read_path_chat", "granted_path":
		items, c, err := rewriteDeltaMap(d)
		if err != nil {
			return nil, false, err
		}
		expanded, changed = items, c
	case "local_listen_chat", "loopback_connect_chat":
		items, c, err := rewriteLocalPortDeltaMap(d)
		if err != nil {
			return nil, false, err
		}
		expanded, changed = items, c
	case "socket_chat", "direct_ip_chat", "socket_permit", "direct_ip_permit", "control_plane_permit":
		item, c, err := rewriteCapabilityDeltaMap(d)
		if err != nil {
			return nil, false, err
		}
		expanded, changed = []map[string]any{item}, c
	default:
		expanded = []map[string]any{d}
	}

	out := make([]map[string]any, 0, len(expanded))
	for _, item := range expanded {
		next, c, err := finalizeAuthorityKindDelta(item, native)
		if err != nil {
			return nil, false, err
		}
		if c {
			changed = true
		}
		out = append(out, next)
	}
	return out, changed, nil
}

func finalizeAuthorityKindDelta(d map[string]any, native bool) (map[string]any, bool, error) {
	kind, _ := d["kind"].(string)
	changed := false
	next := d
	ensureCloned := func() {
		if !changed {
			next = cloneAnyMap(d)
			changed = true
		}
	}

	if kind == "" && !native {
		// Legacy pre-kind rows (such as pre-revision-5 corpus fixtures) have no $.kind field.
		return d, false, nil
	}
	if kind == "generic_grant" {
		ensureCloned()
		next["kind"] = "grant"
		kind = "grant"
	}
	if !isValidAuthorityKind(kind) {
		return nil, false, fmt.Errorf("unknown authority kind %q", kind)
	}
	for _, field := range retiredAuthorityDeltaFields {
		if _, exists := next[field]; exists {
			ensureCloned()
			delete(next, field)
		}
	}
	if native {
		requiredDefaults := map[string]any{
			"ask_quiet":         nil,
			"chat_session_id":   "",
			"grant":             nil,
			"trust_destination": nil,
			"ttl_seconds":       json.Number("0"),
		}
		for k, def := range requiredDefaults {
			if _, exists := next[k]; !exists {
				ensureCloned()
				next[k] = def
			}
		}
		if dirs, exists := next["create_directories"]; exists {
			if dirs == nil {
				ensureCloned()
				delete(next, "create_directories")
			} else if slice, ok := dirs.([]any); ok && len(slice) == 0 {
				ensureCloned()
				delete(next, "create_directories")
			}
		}
	}
	return next, changed, nil
}

func rewriteAuthorityKindsOptionMap(opt map[string]any, native bool) (bool, error) {
	auth, _ := opt["authority"].([]any)
	if len(auth) == 0 {
		return false, nil
	}
	changed := false
	next := make([]any, 0, len(auth))
	for _, raw := range auth {
		dm, ok := raw.(map[string]any)
		if !ok {
			return false, fmt.Errorf("authority delta must be an object")
		}
		rewritten, c, err := rewriteAuthorityKindsDeltaMap(dm, native)
		if err != nil {
			return false, err
		}
		if c {
			changed = true
		}
		for _, item := range rewritten {
			next = append(next, item)
		}
	}
	if changed {
		opt["authority"] = next
	}
	return changed, nil
}

func rewriteAuthorityKindsOptionJSON(raw []byte) ([]byte, bool, error) {
	var opt map[string]any
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if err := dec.Decode(&opt); err != nil || opt == nil {
		return nil, false, fmt.Errorf("option must be a JSON object")
	}
	changed, err := rewriteAuthorityKindsOptionMap(opt, false)
	if err != nil || !changed {
		return raw, false, err
	}
	enc, err := json.Marshal(opt)
	return enc, true, err
}

func rewriteAuthorityKindsCheckpointPayloadJSON(raw []byte) ([]byte, bool, error) {
	var payload map[string]any
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if err := dec.Decode(&payload); err != nil || payload == nil {
		return nil, false, fmt.Errorf("checkpoint payload must be an object")
	}
	plan, _ := payload["approval_plan"].(map[string]any)
	if plan == nil {
		return raw, false, nil
	}
	changed := false
	options, _ := plan["options"].([]any)
	for _, item := range options {
		opt, ok := item.(map[string]any)
		if !ok {
			continue
		}
		c, err := rewriteAuthorityKindsOptionMap(opt, false)
		if err != nil {
			return nil, false, err
		}
		if c {
			changed = true
		}
	}
	if !changed {
		return raw, false, nil
	}
	enc, err := json.Marshal(payload)
	return enc, true, err
}

func rewriteAuthorityKindsNativeAuthorityBody(body string) (string, string, bool, error) {
	val, err := decodeNativeAuthorityEnvelope(body)
	if err != nil {
		return "", "", false, err
	}
	options, ok := val.([]any)
	if !ok {
		return "", "", false, fmt.Errorf("native authority value must be an array")
	}
	changed := false
	for _, item := range options {
		opt, ok := item.(map[string]any)
		if !ok {
			return "", "", false, fmt.Errorf("native authority option must be an object")
		}
		c, err := rewriteAuthorityKindsOptionMap(opt, true)
		if err != nil {
			return "", "", false, err
		}
		if c {
			changed = true
		}
	}
	if !changed {
		return body, "", false, nil
	}
	encoded, err := encodeNativeAuthorityEnvelope(options)
	if err != nil {
		return "", "", false, err
	}
	sum := sha256.Sum256([]byte(encoded))
	return encoded, hex.EncodeToString(sum[:]), true, nil
}
