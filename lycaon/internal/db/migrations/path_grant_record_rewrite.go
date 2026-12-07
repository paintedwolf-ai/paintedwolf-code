package migrations

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"unicode/utf8"
)

func canonicalMigrationPath(raw string) string {
	path := strings.TrimSpace(raw)
	if path == "" || strings.ContainsRune(path, 0) {
		return ""
	}
	if path == "~" || strings.HasPrefix(path, "~/") || strings.HasPrefix(path, "~"+string(filepath.Separator)) {
		home, err := os.UserHomeDir()
		if err != nil || strings.TrimSpace(home) == "" {
			return ""
		}
		if path == "~" {
			path = home
		} else {
			path = filepath.Join(home, path[2:])
		}
	}
	if !filepath.IsAbs(path) {
		return ""
	}
	cleaned := filepath.Clean(path)
	if resolved, err := filepath.EvalSymlinks(cleaned); err == nil {
		return filepath.Clean(resolved)
	}
	var tail []string
	cur := cleaned
	for {
		parent := filepath.Dir(cur)
		if parent == cur {
			return cleaned
		}
		tail = append(tail, filepath.Base(cur))
		cur = parent
		if resolved, err := filepath.EvalSymlinks(cur); err == nil {
			parts := make([]string, 0, len(tail)+1)
			parts = append(parts, filepath.Clean(resolved))
			for i := len(tail) - 1; i >= 0; i-- {
				parts = append(parts, tail[i])
			}
			return filepath.Clean(filepath.Join(parts...))
		}
	}
}

func deltaKindFromJSON(raw string) string {
	var d struct {
		Kind string `json:"kind"`
	}
	_ = json.Unmarshal([]byte(raw), &d)
	return d.Kind
}

func genericGrantPathKeyJSON(raw []byte) string {
	var d map[string]any
	if err := json.Unmarshal(raw, &d); err != nil {
		return ""
	}
	return genericGrantPathKeyMap(d)
}

func genericGrantPathKeyMap(d map[string]any) string {
	if s, _ := d["kind"].(string); s != "generic_grant" {
		return ""
	}
	grant, _ := d["grant"].(map[string]any)
	if grant == nil {
		return ""
	}
	pred, _ := grant["predicate"].(map[string]any)
	if pred == nil {
		return ""
	}
	pathObj, _ := pred["path"].(map[string]any)
	if pathObj == nil {
		return ""
	}
	p, _ := pathObj["path"].(string)
	access, _ := pathObj["access"].(string)
	tree, _ := pathObj["tree"].(bool)
	if p == "" || access == "" {
		return ""
	}
	return fmt.Sprintf("%s\x00%s\x00%t", p, access, tree)
}

func rewriteDeltaJSON(raw []byte) ([][]byte, bool, error) {
	var m map[string]any
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if err := dec.Decode(&m); err != nil || m == nil {
		return nil, false, fmt.Errorf("delta must be a JSON object")
	}
	outMaps, changed, err := rewriteDeltaMap(m)
	if err != nil {
		return nil, false, err
	}
	if !changed {
		return [][]byte{raw}, false, nil
	}
	out := make([][]byte, 0, len(outMaps))
	for _, dm := range outMaps {
		enc, err := json.Marshal(dm)
		if err != nil {
			return nil, false, err
		}
		out = append(out, enc)
	}
	return out, true, nil
}

func rewriteDeltaMap(d map[string]any) ([]map[string]any, bool, error) {
	kind, _ := d["kind"].(string)
	switch kind {
	case "write_root_chat":
		return rewritePathListDelta(d, "write_roots", "write", true)
	case "read_path_chat":
		return rewritePathListDelta(d, "read_paths", "read", false)
	case "granted_path":
		return rewriteGrantedPathDelta(d)
	case "generic_grant":
		changed := rewriteLegacyGenericGrant(d)
		return []map[string]any{d}, changed, nil
	default:
		return []map[string]any{d}, false, nil
	}
}

func rewritePathListDelta(d map[string]any, listField, access string, tree bool) ([]map[string]any, bool, error) {
	rawList, _ := d[listField].([]any)
	var paths []string
	for _, item := range rawList {
		if s, ok := item.(string); ok && strings.TrimSpace(s) != "" {
			paths = append(paths, s)
		}
	}
	grantMap, _ := d["grant"].(map[string]any)
	if len(paths) == 0 && grantMap != nil {
		if pred, _ := grantMap["predicate"].(map[string]any); pred != nil {
			if pat, _ := pred["pattern"].(string); strings.TrimSpace(pat) != "" {
				paths = []string{pat}
			}
		}
	}
	if len(paths) == 0 {
		return nil, false, fmt.Errorf("%s delta has no paths", d["kind"])
	}
	chatSession, _ := d["chat_session_id"].(string)
	var out []map[string]any
	for i, rawPath := range paths {
		canonical := canonicalMigrationPath(rawPath)
		if canonical == "" {
			canonical = strings.TrimSpace(rawPath)
		}
		next := cloneAnyMap(d)
		next["kind"] = "generic_grant"
		delete(next, "chat_session_id")
		delete(next, "write_roots")
		delete(next, "read_paths")
		delete(next, "granted_path")
		g := cloneAnyMap(grantMap)
		if g == nil {
			g = map[string]any{}
		}
		if s, _ := g["scope"].(string); strings.TrimSpace(s) == "" {
			g["scope"] = "chat"
		}
		if s, _ := g["chat_session_id"].(string); strings.TrimSpace(s) == "" && chatSession != "" {
			g["chat_session_id"] = chatSession
		}
		if i > 0 {
			if baseID, _ := g["id"].(string); baseID != "" {
				g["id"] = derivedExtraGrantID(baseID, i)
			}
		}
		if ttl := d["ttl_seconds"]; ttl != nil {
			if g["ttl_seconds"] == nil || isZeroNumber(g["ttl_seconds"]) {
				g["ttl_seconds"] = ttl
			}
		}
		delete(g, "granted_path")
		g["predicate"] = map[string]any{
			"category": "path",
			"pattern":  canonical,
			"path": map[string]any{
				"path":   canonical,
				"access": access,
				"tree":   tree,
			},
		}
		next["grant"] = g
		out = append(out, next)
	}
	return out, true, nil
}

func rewriteGrantedPathDelta(d map[string]any) ([]map[string]any, bool, error) {
	gp, _ := d["granted_path"].(map[string]any)
	if gp == nil {
		return nil, false, fmt.Errorf("granted_path delta missing granted_path")
	}
	rawPath, _ := gp["path"].(string)
	canonical := canonicalMigrationPath(rawPath)
	if canonical == "" {
		canonical = strings.TrimSpace(rawPath)
	}
	if canonical == "" {
		return nil, false, fmt.Errorf("granted_path delta has empty path")
	}
	access := "read"
	if a, _ := gp["access"].(string); a == "read" || a == "write" {
		access = a
	} else if w, _ := gp["write"].(bool); w {
		access = "write"
	}
	tree, _ := gp["tree"].(bool)
	chatSession, _ := d["chat_session_id"].(string)

	next := cloneAnyMap(d)
	next["kind"] = "generic_grant"
	delete(next, "chat_session_id")
	delete(next, "granted_path")
	g, _ := next["grant"].(map[string]any)
	g = cloneAnyMap(g)
	if g == nil {
		g = map[string]any{}
	}
	if s, _ := g["chat_session_id"].(string); strings.TrimSpace(s) == "" && chatSession != "" {
		g["chat_session_id"] = chatSession
	}
	delete(g, "granted_path")
	g["predicate"] = map[string]any{
		"category": "path",
		"pattern":  canonical,
		"path": map[string]any{
			"path":   canonical,
			"access": access,
			"tree":   tree,
		},
	}
	next["grant"] = g
	return []map[string]any{next}, true, nil
}

func rewriteLegacyGenericGrant(d map[string]any) bool {
	g, _ := d["grant"].(map[string]any)
	if g == nil {
		return false
	}
	pred, _ := g["predicate"].(map[string]any)
	if pred == nil {
		return false
	}
	cat, _ := pred["category"].(string)
	if cat == "write_root" {
		rawPath, _ := pred["pattern"].(string)
		canonical := canonicalMigrationPath(rawPath)
		if canonical == "" {
			canonical = strings.TrimSpace(rawPath)
		}
		pred["category"] = "path"
		pred["pattern"] = canonical
		pred["path"] = map[string]any{
			"path":   canonical,
			"access": "write",
			"tree":   true,
		}
		delete(g, "granted_path")
		return true
	}
	if cat == "read_path" {
		rawPath, _ := pred["pattern"].(string)
		canonical := canonicalMigrationPath(rawPath)
		if canonical == "" {
			canonical = strings.TrimSpace(rawPath)
		}
		pred["category"] = "path"
		pred["pattern"] = canonical
		pred["path"] = map[string]any{
			"path":   canonical,
			"access": "read",
			"tree":   false,
		}
		delete(g, "granted_path")
		return true
	}
	if gp, _ := g["granted_path"].(map[string]any); gp != nil {
		rawPath, _ := gp["path"].(string)
		canonical := canonicalMigrationPath(rawPath)
		if canonical == "" {
			canonical = strings.TrimSpace(rawPath)
		}
		access := "read"
		if a, _ := gp["access"].(string); a == "read" || a == "write" {
			access = a
		} else if w, _ := gp["write"].(bool); w {
			access = "write"
		}
		tree, _ := gp["tree"].(bool)
		pred["category"] = "path"
		pred["pattern"] = canonical
		pred["path"] = map[string]any{
			"path":   canonical,
			"access": access,
			"tree":   tree,
		}
		delete(g, "granted_path")
		return true
	}
	return false
}

func rewriteAuthoritySlice(items []any) ([]any, bool, error) {
	changed := false
	expanded := make([]map[string]any, 0, len(items))
	for _, raw := range items {
		dm, ok := raw.(map[string]any)
		if !ok {
			return nil, false, fmt.Errorf("authority delta must be an object")
		}
		rewritten, c, err := rewriteDeltaMap(dm)
		if err != nil {
			return nil, false, err
		}
		if c {
			changed = true
		}
		expanded = append(expanded, rewritten...)
	}
	// Deduplicate generic_grant deltas covering the same path predicate within
	// one option, preferring a durable (project/device) grant over a redundant chat one.
	seenIdx := map[string]int{}
	deduped := make([]any, 0, len(expanded))
	for _, dm := range expanded {
		pk := genericGrantPathKeyMap(dm)
		if pk == "" {
			deduped = append(deduped, dm)
			continue
		}
		if prevIdx, exists := seenIdx[pk]; exists {
			changed = true
			prev := deduped[prevIdx].(map[string]any)
			if grantScopeRank(dm) > grantScopeRank(prev) {
				deduped[prevIdx] = dm
			}
			continue
		}
		seenIdx[pk] = len(deduped)
		deduped = append(deduped, dm)
	}
	return deduped, changed, nil
}

func grantScopeRank(d map[string]any) int {
	g, _ := d["grant"].(map[string]any)
	if g == nil {
		return 0
	}
	switch s, _ := g["scope"].(string); s {
	case "device":
		return 3
	case "project":
		return 2
	case "chat":
		return 1
	default:
		return 0
	}
}

func rewriteOptionMap(opt map[string]any) (bool, error) {
	auth, _ := opt["authority"].([]any)
	if len(auth) == 0 {
		return false, nil
	}
	next, changed, err := rewriteAuthoritySlice(auth)
	if err != nil {
		return false, err
	}
	if changed {
		opt["authority"] = next
	}
	return changed, nil
}

func rewriteOptionJSON(raw []byte) ([]byte, bool, error) {
	var opt map[string]any
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if err := dec.Decode(&opt); err != nil || opt == nil {
		return nil, false, fmt.Errorf("option must be a JSON object")
	}
	changed, err := rewriteOptionMap(opt)
	if err != nil || !changed {
		return raw, false, err
	}
	enc, err := json.Marshal(opt)
	return enc, true, err
}

func rewriteCheckpointPayloadJSON(raw []byte) ([]byte, bool, error) {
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
	options, _ := plan["options"].([]any)
	if len(options) == 0 {
		return raw, false, nil
	}
	changed := false
	for _, item := range options {
		opt, ok := item.(map[string]any)
		if !ok {
			continue
		}
		c, err := rewriteOptionMap(opt)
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

// rewriteNativeAuthorityBody decodes a native_approval_authority_v1 envelope,
// rewrites every option's authority deltas, re-encodes canonically, and returns
// the updated body and recomputed SHA-256 hex digest.
func rewriteNativeAuthorityBody(body string) (string, string, bool, error) {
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
		c, err := rewriteNativeOptionMap(opt)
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

func rewriteNativeOptionMap(opt map[string]any) (bool, error) {
	auth, _ := opt["authority"].([]any)
	if len(auth) == 0 {
		return false, nil
	}
	// Remember which zero-valued struct keys were explicitly encoded on input
	// so native_approval_authority_v1 strict field checks keep seeing them.
	hasChatSession := false
	hasWriteRoots := false
	hasReadPaths := false
	hasGrantedPath := false
	for _, raw := range auth {
		if dm, ok := raw.(map[string]any); ok {
			if _, ok := dm["chat_session_id"]; ok {
				hasChatSession = true
			}
			if _, ok := dm["write_roots"]; ok {
				hasWriteRoots = true
			}
			if _, ok := dm["read_paths"]; ok {
				hasReadPaths = true
			}
			if _, ok := dm["granted_path"]; ok {
				hasGrantedPath = true
			}
		}
	}
	next, changed, err := rewriteAuthoritySlice(auth)
	if err != nil {
		return false, err
	}
	for _, raw := range next {
		dm, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		if hasChatSession {
			if _, ok := dm["chat_session_id"]; !ok {
				dm["chat_session_id"] = ""
			}
		}
		if hasWriteRoots {
			if _, ok := dm["write_roots"]; !ok {
				dm["write_roots"] = nil
			}
		}
		if hasReadPaths {
			if _, ok := dm["read_paths"]; !ok {
				dm["read_paths"] = nil
			}
		}
		if hasGrantedPath {
			if _, ok := dm["granted_path"]; !ok {
				dm["granted_path"] = nil
			}
		}
		if g, ok := dm["grant"].(map[string]any); ok && g != nil {
			if _, hasRemoved := g["granted_path"]; hasRemoved {
				delete(g, "granted_path")
				changed = true
			}
		}
	}
	if changed {
		opt["authority"] = next
	}
	return changed, nil
}

func decodeNativeAuthorityEnvelope(raw string) (any, error) {
	var env []json.RawMessage
	if err := json.Unmarshal([]byte(raw), &env); err != nil || len(env) != 3 {
		return nil, fmt.Errorf("invalid native authority envelope")
	}
	var domain string
	var version int
	if err := json.Unmarshal(env[0], &domain); err != nil || domain != "native_approval_authority" {
		return nil, fmt.Errorf("unexpected native authority domain %q", domain)
	}
	if err := json.Unmarshal(env[1], &version); err != nil || version != 1 {
		return nil, fmt.Errorf("unexpected native authority version %d", version)
	}
	return decodeNativeValueNode(env[2])
}

func decodeNativeValueNode(raw json.RawMessage) (any, error) {
	var pair []json.RawMessage
	if err := json.Unmarshal(raw, &pair); err != nil || len(pair) == 0 {
		return nil, fmt.Errorf("invalid native value node")
	}
	var tag string
	if err := json.Unmarshal(pair[0], &tag); err != nil {
		return nil, err
	}
	switch tag {
	case "null":
		return nil, nil
	case "bool":
		var b bool
		if len(pair) != 2 || json.Unmarshal(pair[1], &b) != nil {
			return nil, fmt.Errorf("invalid native bool")
		}
		return b, nil
	case "utf8":
		var s string
		if len(pair) != 2 || json.Unmarshal(pair[1], &s) != nil {
			return nil, fmt.Errorf("invalid native utf8")
		}
		return s, nil
	case "bytes_base64":
		var b64 string
		if len(pair) != 2 || json.Unmarshal(pair[1], &b64) != nil {
			return nil, fmt.Errorf("invalid native bytes_base64")
		}
		decoded, err := base64.StdEncoding.DecodeString(b64)
		if err != nil {
			return nil, err
		}
		return string(decoded), nil
	case "number":
		var s string
		if len(pair) != 2 || json.Unmarshal(pair[1], &s) != nil {
			return nil, fmt.Errorf("invalid native number")
		}
		return json.Number(s), nil
	case "array":
		var items []json.RawMessage
		if len(pair) != 2 || json.Unmarshal(pair[1], &items) != nil {
			return nil, fmt.Errorf("invalid native array")
		}
		out := make([]any, 0, len(items))
		for _, item := range items {
			v, err := decodeNativeValueNode(item)
			if err != nil {
				return nil, err
			}
			out = append(out, v)
		}
		return out, nil
	case "object":
		var entries [][]json.RawMessage
		if len(pair) != 2 || json.Unmarshal(pair[1], &entries) != nil {
			return nil, fmt.Errorf("invalid native object")
		}
		out := make(map[string]any, len(entries))
		for _, entry := range entries {
			if len(entry) != 2 {
				return nil, fmt.Errorf("invalid native object entry")
			}
			kv, err := decodeNativeValueNode(entry[0])
			if err != nil {
				return nil, err
			}
			ks, ok := kv.(string)
			if !ok {
				return nil, fmt.Errorf("native object key must be string")
			}
			vv, err := decodeNativeValueNode(entry[1])
			if err != nil {
				return nil, err
			}
			out[ks] = vv
		}
		return out, nil
	default:
		return nil, fmt.Errorf("unknown native value tag %q", tag)
	}
}

func encodeNativeAuthorityEnvelope(v any) (string, error) {
	var b strings.Builder
	b.WriteString(`["native_approval_authority",1,`)
	if err := writeNativeValueNode(&b, v); err != nil {
		return "", err
	}
	b.WriteByte(']')
	return b.String(), nil
}

func writeNativeValueNode(b *strings.Builder, v any) error {
	switch val := v.(type) {
	case nil:
		b.WriteString(`["null"]`)
	case bool:
		if val {
			b.WriteString(`["bool",true]`)
		} else {
			b.WriteString(`["bool",false]`)
		}
	case string:
		return writeNativeString(b, val)
	case json.Number:
		raw, err := json.Marshal(string(val))
		if err != nil {
			return err
		}
		b.WriteString(`["number",`)
		b.Write(raw)
		b.WriteByte(']')
	case int, int64, float64:
		numRaw, err := json.Marshal(val)
		if err != nil {
			return err
		}
		strRaw, err := json.Marshal(string(numRaw))
		if err != nil {
			return err
		}
		b.WriteString(`["number",`)
		b.Write(strRaw)
		b.WriteByte(']')
	case []any:
		b.WriteString(`["array",[`)
		for i, item := range val {
			if i > 0 {
				b.WriteByte(',')
			}
			if err := writeNativeValueNode(b, item); err != nil {
				return err
			}
		}
		b.WriteString(`]]`)
	case map[string]any:
		keys := make([]string, 0, len(val))
		for k := range val {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		b.WriteString(`["object",[`)
		for i, k := range keys {
			if i > 0 {
				b.WriteByte(',')
			}
			b.WriteByte('[')
			if err := writeNativeString(b, k); err != nil {
				return err
			}
			b.WriteByte(',')
			if err := writeNativeValueNode(b, val[k]); err != nil {
				return err
			}
			b.WriteByte(']')
		}
		b.WriteString(`]]`)
	default:
		return fmt.Errorf("unsupported native value type %T", v)
	}
	return nil
}

func writeNativeString(b *strings.Builder, s string) error {
	if utf8.ValidString(s) {
		raw, err := json.Marshal(s)
		if err != nil {
			return err
		}
		b.WriteString(`["utf8",`)
		b.Write(raw)
		b.WriteByte(']')
		return nil
	}
	b.WriteString(`["bytes_base64","`)
	b.WriteString(base64.StdEncoding.EncodeToString([]byte(s)))
	b.WriteString(`"]`)
	return nil
}

func cloneAnyMap(m map[string]any) map[string]any {
	if m == nil {
		return nil
	}
	out := make(map[string]any, len(m))
	for k, v := range m {
		out[k] = cloneAnyValue(v)
	}
	return out
}

func cloneAnyValue(v any) any {
	switch val := v.(type) {
	case map[string]any:
		return cloneAnyMap(val)
	case []any:
		out := make([]any, len(val))
		for i := range val {
			out[i] = cloneAnyValue(val[i])
		}
		return out
	default:
		return v
	}
}

func isZeroNumber(v any) bool {
	switch n := v.(type) {
	case int:
		return n == 0
	case int64:
		return n == 0
	case float64:
		return n == 0
	case json.Number:
		return n.String() == "0"
	default:
		return false
	}
}
