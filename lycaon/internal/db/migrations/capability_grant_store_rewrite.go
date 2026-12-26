package migrations

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
)

func rewriteCapabilityDeltaJSON(raw []byte) (map[string]any, bool, error) {
	var m map[string]any
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if err := dec.Decode(&m); err != nil || m == nil {
		return nil, false, fmt.Errorf("delta must be a JSON object")
	}
	return rewriteCapabilityDeltaMap(m)
}

func rewriteCapabilityDeltaMap(d map[string]any) (map[string]any, bool, error) {
	kind, _ := d["kind"].(string)
	switch kind {
	case "socket_chat":
		return rewriteSocketChatDelta(d)
	case "generic_grant":
		return rewriteSocketGrantDelta(d)
	case "direct_ip_chat":
		return rewriteDirectIPChatDelta(d)
	case "socket_permit":
		return rewriteSocketPermitDelta(d)
	case "direct_ip_permit":
		return rewriteDirectIPPermitDelta(d)
	case "control_plane_permit":
		return rewriteControlPlanePermitDelta(d)
	default:
		return d, false, nil
	}
}

func socketPatternFromTargets(targets []any) string {
	if len(targets) == 0 {
		return ""
	}
	if len(targets) == 1 {
		if m, ok := targets[0].(map[string]any); ok {
			p, _ := m["approved_path"].(string)
			return strings.TrimSpace(p)
		}
	}
	paths := make([]string, 0, len(targets))
	for _, raw := range targets {
		if m, ok := raw.(map[string]any); ok {
			if p, _ := m["approved_path"].(string); strings.TrimSpace(p) != "" {
				paths = append(paths, strings.TrimSpace(p))
			}
		}
	}
	sort.Strings(paths)
	return strings.Join(paths, ", ")
}

// rewriteSocketGrantDelta moves the one socket a saved grant named beside its
// predicate into the predicate.
func rewriteSocketGrantDelta(d map[string]any) (map[string]any, bool, error) {
	grant, _ := d["grant"].(map[string]any)
	predicate, _ := grant["predicate"].(map[string]any)
	if predicate["category"] != "socket_path" {
		return d, false, nil
	}
	approved, _ := grant["approved_path"].(string)
	resolved, _ := grant["resolved_path"].(string)
	if approved == "" && resolved == "" {
		return d, false, nil
	}
	if predicate["socket"] == nil {
		target := map[string]any{"approved_path": strings.TrimSpace(approved), "resolved_path": strings.TrimSpace(resolved)}
		if binding := grant["socket_binding"]; binding != nil {
			target["binding"] = binding
		}
		predicate["socket"] = map[string]any{"targets": []any{target}}
	}
	delete(grant, "approved_path")
	delete(grant, "resolved_path")
	delete(grant, "socket_binding")
	return d, true, nil
}

func rewriteSocketChatDelta(d map[string]any) (map[string]any, bool, error) {
	targets, _ := d["sockets"].([]any)
	chatSession, _ := d["chat_session_id"].(string)
	next := cloneAnyMap(d)
	next["kind"] = "generic_grant"
	delete(next, "chat_session_id")
	delete(next, "action_digest")
	delete(next, "sockets")
	delete(next, "ttl_seconds")
	g, _ := next["grant"].(map[string]any)
	if g == nil {
		g = map[string]any{}
	} else {
		g = cloneAnyMap(g)
	}
	if s, _ := g["scope"].(string); strings.TrimSpace(s) == "" {
		g["scope"] = "chat"
	}
	if s, _ := g["chat_session_id"].(string); strings.TrimSpace(s) == "" && strings.TrimSpace(chatSession) != "" {
		g["chat_session_id"] = strings.TrimSpace(chatSession)
	}
	if ttl := d["ttl_seconds"]; ttl != nil && (g["ttl_seconds"] == nil || isZeroNumber(g["ttl_seconds"])) {
		g["ttl_seconds"] = ttl
	}
	pattern := socketPatternFromTargets(targets)
	if pattern == "" {
		if pred, _ := g["predicate"].(map[string]any); pred != nil {
			pattern, _ = pred["pattern"].(string)
		}
	}
	pred := map[string]any{
		"category": "socket_path",
		"pattern":  pattern,
	}
	if len(targets) > 0 {
		pred["socket"] = map[string]any{"targets": targets}
	}
	g["predicate"] = pred
	next["grant"] = g
	return next, true, nil
}

func directIPPatternFromLease(lease map[string]any) string {
	if s, _ := lease["CommandSummary"].(string); strings.TrimSpace(s) != "" {
		return strings.TrimSpace(s)
	}
	if s, _ := lease["ChatConfinementDigest"].(string); strings.TrimSpace(s) != "" {
		return strings.TrimSpace(s)
	}
	if s, _ := lease["ActionDigest"].(string); strings.TrimSpace(s) != "" {
		return strings.TrimSpace(s)
	}
	return ""
}

func rewriteDirectIPChatDelta(d map[string]any) (map[string]any, bool, error) {
	lease, ok := d["direct_ip_lease"].(map[string]any)
	if !ok || len(lease) == 0 {
		return nil, false, fmt.Errorf("direct_ip_chat requires direct_ip_lease")
	}
	chatSession, _ := d["chat_session_id"].(string)
	next := cloneAnyMap(d)
	next["kind"] = "generic_grant"
	delete(next, "chat_session_id")
	delete(next, "direct_ip_lease")
	delete(next, "ttl_seconds")
	g, _ := next["grant"].(map[string]any)
	if g == nil {
		g = map[string]any{}
	} else {
		g = cloneAnyMap(g)
	}
	if s, _ := g["scope"].(string); strings.TrimSpace(s) == "" {
		g["scope"] = "chat"
	}
	if s, _ := g["chat_session_id"].(string); strings.TrimSpace(s) == "" && strings.TrimSpace(chatSession) != "" {
		g["chat_session_id"] = strings.TrimSpace(chatSession)
	}
	if ttl := d["ttl_seconds"]; ttl != nil && (g["ttl_seconds"] == nil || isZeroNumber(g["ttl_seconds"])) {
		g["ttl_seconds"] = ttl
	}
	pattern := ""
	if pred, _ := g["predicate"].(map[string]any); pred != nil {
		pattern, _ = pred["pattern"].(string)
	}
	if strings.TrimSpace(pattern) == "" {
		pattern = directIPPatternFromLease(lease)
	}
	g["predicate"] = map[string]any{
		"category":  "direct_ip",
		"pattern":   pattern,
		"direct_ip": map[string]any{"lease": cloneAnyMap(lease)},
	}
	next["grant"] = g
	return next, true, nil
}

func permitIdentityMap(d map[string]any) (map[string]any, string, error) {
	sessionID, _ := d["session_id"].(string)
	toolCallID, _ := d["tool_call_id"].(string)
	executionID, hasExecID := d["execution_id"].(string)
	if strings.TrimSpace(sessionID) == "" || strings.TrimSpace(toolCallID) == "" {
		return nil, "", fmt.Errorf("permit requires session_id and tool_call_id")
	}
	id := map[string]any{
		"session_id":   strings.TrimSpace(sessionID),
		"tool_call_id": strings.TrimSpace(toolCallID),
	}
	if hasExecID {
		id["execution_id"] = executionID
	}
	key := strings.TrimSpace(sessionID) + "\x01" + strings.TrimSpace(toolCallID) + "\x01" + executionID
	return id, key, nil
}

func migratedOnceGrantID(category, key string) string {
	sum := sha256.Sum256([]byte("once\x00" + category + "\x00" + key))
	return "grant_once_" + hex.EncodeToString(sum[:8])
}

func rewriteSocketPermitDelta(d map[string]any) (map[string]any, bool, error) {
	targets, ok := d["sockets"].([]any)
	if !ok || len(targets) == 0 {
		return nil, false, fmt.Errorf("socket_permit requires non-empty sockets")
	}
	actionDigest, _ := d["action_digest"].(string)
	actionDigest = strings.TrimSpace(actionDigest)
	if actionDigest == "" {
		return nil, false, fmt.Errorf("socket_permit requires action_digest")
	}
	ident, identKey, err := permitIdentityMap(d)
	if err != nil {
		return nil, false, fmt.Errorf("socket_permit: %w", err)
	}
	pattern := socketPatternFromTargets(targets)
	chatSession, _ := d["chat_session_id"].(string)
	g := map[string]any{
		"id":    migratedOnceGrantID("socket_path", identKey+"\x01"+actionDigest+"\x01"+pattern),
		"scope": "once",
		"predicate": map[string]any{
			"category": "socket_path",
			"pattern":  pattern,
			"socket":   map[string]any{"targets": targets},
		},
		"permit": map[string]any{
			"identity":      ident,
			"action_digest": actionDigest,
		},
	}
	if strings.TrimSpace(chatSession) != "" {
		g["chat_session_id"] = strings.TrimSpace(chatSession)
	}
	return map[string]any{"kind": "generic_grant", "grant": g}, true, nil
}

func rewriteDirectIPPermitDelta(d map[string]any) (map[string]any, bool, error) {
	lease, ok := d["direct_ip_lease"].(map[string]any)
	if !ok || len(lease) == 0 {
		return nil, false, fmt.Errorf("direct_ip_permit requires direct_ip_lease")
	}
	actionDigest, _ := d["action_digest"].(string)
	actionDigest = strings.TrimSpace(actionDigest)
	if actionDigest == "" {
		actionDigest, _ = lease["ActionDigest"].(string)
		actionDigest = strings.TrimSpace(actionDigest)
	}
	reqDigest, _ := lease["RequestDigest"].(string)
	confDigest, _ := lease["ConfinementDigest"].(string)
	if actionDigest == "" || strings.TrimSpace(reqDigest) == "" || strings.TrimSpace(confDigest) == "" {
		return nil, false, fmt.Errorf("direct_ip_permit requires action, request, and confinement digests")
	}
	ident, identKey, err := permitIdentityMap(d)
	if err != nil {
		return nil, false, fmt.Errorf("direct_ip_permit: %w", err)
	}
	g := map[string]any{
		"id":    migratedOnceGrantID("direct_ip", identKey+"\x01"+actionDigest),
		"scope": "once",
		"predicate": map[string]any{
			"category":  "direct_ip",
			"pattern":   directIPPatternFromLease(lease),
			"direct_ip": map[string]any{"lease": cloneAnyMap(lease)},
		},
		"permit": map[string]any{
			"identity":           ident,
			"action_digest":      actionDigest,
			"request_digest":     strings.TrimSpace(reqDigest),
			"confinement_digest": strings.TrimSpace(confDigest),
		},
	}
	return map[string]any{"kind": "generic_grant", "grant": g}, true, nil
}

func rewriteControlPlanePermitDelta(d map[string]any) (map[string]any, bool, error) {
	cp, ok := d["control_plane_access"].(map[string]any)
	if !ok || len(cp) == 0 {
		return nil, false, fmt.Errorf("control_plane_permit requires control_plane_access")
	}
	actionDigest, _ := d["action_digest"].(string)
	actionDigest = strings.TrimSpace(actionDigest)
	if actionDigest == "" {
		return nil, false, fmt.Errorf("control_plane_permit requires action_digest")
	}
	ident, identKey, err := permitIdentityMap(d)
	if err != nil {
		return nil, false, fmt.Errorf("control_plane_permit: %w", err)
	}
	path := ""
	if binding, _ := cp["binding"].(map[string]any); binding != nil {
		path, _ = binding["path"].(string)
	}
	projectID, _ := cp["project_id"].(string)
	g := map[string]any{
		"id":         migratedOnceGrantID("control_plane", identKey+"\x01"+actionDigest+"\x01"+path),
		"scope":      "once",
		"project_id": projectID,
		"predicate": map[string]any{
			"category":      "control_plane",
			"pattern":       path,
			"control_plane": cloneAnyMap(cp),
		},
		"permit": map[string]any{
			"identity":      ident,
			"action_digest": actionDigest,
		},
	}
	return map[string]any{"kind": "generic_grant", "grant": g}, true, nil
}

func rewriteCapabilityOptionMap(opt map[string]any) (bool, error) {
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
		rewritten, c, err := rewriteCapabilityDeltaMap(dm)
		if err != nil {
			return false, err
		}
		if c {
			changed = true
		}
		next = append(next, rewritten)
	}
	if changed {
		opt["authority"] = next
	}
	return changed, nil
}

func rewriteCapabilityOptionJSON(raw []byte) ([]byte, bool, error) {
	var opt map[string]any
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if err := dec.Decode(&opt); err != nil || opt == nil {
		return nil, false, fmt.Errorf("option must be a JSON object")
	}
	changed, err := rewriteCapabilityOptionMap(opt)
	if err != nil || !changed {
		return raw, false, err
	}
	enc, err := json.Marshal(opt)
	return enc, true, err
}

func rewriteCapabilityCheckpointPayloadJSON(raw []byte) ([]byte, bool, error) {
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
		c, err := rewriteCapabilityOptionMap(opt)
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

func rewriteCapabilityNativeAuthorityBody(body string) (string, string, bool, error) {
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
		c, err := rewriteCapabilityOptionMap(opt)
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
