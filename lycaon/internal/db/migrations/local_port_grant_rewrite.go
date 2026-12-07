package migrations

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"sort"
	"strconv"
	"strings"
)

type localPortSpec struct {
	Port    int
	AnyPort bool
	Listen  bool
	Connect bool
}

func (p localPortSpec) directionLabel() string {
	switch {
	case p.Listen && p.Connect:
		return "listen and connect"
	case p.Listen:
		return "listen"
	case p.Connect:
		return "connect"
	default:
		return ""
	}
}

func (p localPortSpec) pattern() string {
	portStr := "any"
	if !p.AnyPort {
		portStr = strconv.Itoa(p.Port)
	}
	dirs := p.directionLabel()
	if dirs == "" {
		return portStr
	}
	return fmt.Sprintf("%s (%s)", portStr, dirs)
}

func (p localPortSpec) toPredicateMap() map[string]any {
	lp := map[string]any{}
	if p.AnyPort {
		lp["any_port"] = true
	} else {
		lp["port"] = p.Port
	}
	if p.Listen {
		lp["listen"] = true
	}
	if p.Connect {
		lp["connect"] = true
	}
	return map[string]any{
		"category":   "local_port",
		"pattern":    p.pattern(),
		"local_port": lp,
	}
}

func localPortSpecFromDeltaMap(d map[string]any) (localPortSpec, bool) {
	if s, _ := d["kind"].(string); s != "generic_grant" {
		return localPortSpec{}, false
	}
	g, _ := d["grant"].(map[string]any)
	if g == nil {
		return localPortSpec{}, false
	}
	pred, _ := g["predicate"].(map[string]any)
	if pred == nil {
		return localPortSpec{}, false
	}
	if cat, _ := pred["category"].(string); cat != "local_port" {
		return localPortSpec{}, false
	}
	lp, _ := pred["local_port"].(map[string]any)
	if lp == nil {
		return localPortSpec{}, false
	}
	anyPort, _ := lp["any_port"].(bool)
	port := 0
	if rawPort, hasPort := lp["port"]; hasPort && rawPort != nil {
		p, ok := jsonInt(rawPort)
		if !ok {
			return localPortSpec{}, false
		}
		port = p
	}
	if anyPort {
		if port != 0 {
			return localPortSpec{}, false
		}
	} else if port < 1 || port > 65535 {
		return localPortSpec{}, false
	}
	listen, _ := lp["listen"].(bool)
	connect, _ := lp["connect"].(bool)
	if !listen && !connect {
		return localPortSpec{}, false
	}
	return localPortSpec{Port: port, AnyPort: anyPort, Listen: listen, Connect: connect}, true
}

func jsonInt(v any) (int, bool) {
	switch n := v.(type) {
	case int:
		return n, true
	case int64:
		return int(n), true
	case float64:
		if float64(int(n)) != n {
			return 0, false
		}
		return int(n), true
	case json.Number:
		i, err := n.Int64()
		if err != nil {
			return 0, false
		}
		return int(i), true
	default:
		return 0, false
	}
}

func parsePortList(raw any) ([]int, bool, error) {
	if raw == nil {
		return nil, true, nil
	}
	list, ok := raw.([]any)
	if !ok {
		return nil, false, fmt.Errorf("ports must be an array")
	}
	if len(list) == 0 {
		return nil, true, nil
	}
	seen := map[int]struct{}{}
	out := make([]int, 0, len(list))
	for _, item := range list {
		p, ok := jsonInt(item)
		if !ok || p < 1 || p > 65535 {
			return nil, false, fmt.Errorf("invalid port number %v", item)
		}
		if _, dup := seen[p]; dup {
			continue
		}
		seen[p] = struct{}{}
		out = append(out, p)
	}
	sort.Ints(out)
	return out, false, nil
}

func rewriteLocalPortDeltaJSON(raw []byte) ([]map[string]any, bool, error) {
	var m map[string]any
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if err := dec.Decode(&m); err != nil || m == nil {
		return nil, false, fmt.Errorf("delta must be a JSON object")
	}
	return rewriteLocalPortDeltaMap(m)
}

func rewriteLocalPortDeltaMap(d map[string]any) ([]map[string]any, bool, error) {
	kind, _ := d["kind"].(string)
	switch kind {
	case "local_listen_chat":
		return rewriteLegacyPortChatDelta(d, "listen_ports", true, false)
	case "loopback_connect_chat":
		return rewriteLegacyPortChatDelta(d, "connect_ports", false, true)
	case "generic_grant":
		changed, err := rewriteLegacyPortGenericGrant(d)
		if err != nil {
			return nil, false, err
		}
		return []map[string]any{d}, changed, nil
	default:
		return []map[string]any{d}, false, nil
	}
}

func rewriteLegacyPortChatDelta(d map[string]any, listField string, listen, connect bool) ([]map[string]any, bool, error) {
	ports, anyPort, err := parsePortList(d[listField])
	if err != nil {
		return nil, false, fmt.Errorf("%s %s: %w", d["kind"], listField, err)
	}
	specs := make([]localPortSpec, 0, max(1, len(ports)))
	if anyPort {
		specs = append(specs, localPortSpec{AnyPort: true, Listen: listen, Connect: connect})
	} else {
		for _, port := range ports {
			specs = append(specs, localPortSpec{Port: port, Listen: listen, Connect: connect})
		}
	}
	grantMap, _ := d["grant"].(map[string]any)
	chatSession, _ := d["chat_session_id"].(string)
	out := make([]map[string]any, 0, len(specs))
	for i, spec := range specs {
		next := cloneAnyMap(d)
		next["kind"] = "generic_grant"
		delete(next, "chat_session_id")
		delete(next, "listen_ports")
		delete(next, "connect_ports")
		delete(next, "ttl_seconds")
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
		g["predicate"] = spec.toPredicateMap()
		next["grant"] = g
		out = append(out, next)
	}
	return out, true, nil
}

func rewriteLegacyPortGenericGrant(d map[string]any) (bool, error) {
	g, _ := d["grant"].(map[string]any)
	if g == nil {
		return false, nil
	}
	pred, _ := g["predicate"].(map[string]any)
	if pred == nil {
		return false, nil
	}
	cat, _ := pred["category"].(string)
	if cat == "local_port" {
		if _, ok := localPortSpecFromDeltaMap(d); !ok {
			return false, fmt.Errorf("invalid local_port predicate in generic_grant")
		}
		return false, nil
	}
	if cat != "local_listen" && cat != "loopback_connect" {
		return false, nil
	}
	pat := strings.TrimSpace(fmt.Sprint(pred["pattern"]))
	if pred["pattern"] == nil {
		pat = ""
	}
	spec := localPortSpec{
		Listen:  cat == "local_listen",
		Connect: cat == "loopback_connect",
	}
	switch {
	case pat == "" || strings.EqualFold(pat, "any"):
		spec.AnyPort = true
	default:
		n, err := strconv.Atoi(pat)
		if err != nil || n < 1 || n > 65535 {
			return false, fmt.Errorf("invalid legacy %s pattern %q", cat, pat)
		}
		spec.Port = n
	}
	g["predicate"] = spec.toPredicateMap()
	return true, nil
}

func mergeLocalPortDeltaMaps(base, extra map[string]any) bool {
	baseSpec, ok1 := localPortSpecFromDeltaMap(base)
	extraSpec, ok2 := localPortSpecFromDeltaMap(extra)
	if !ok1 || !ok2 || baseSpec.AnyPort != extraSpec.AnyPort || baseSpec.Port != extraSpec.Port {
		return false
	}
	merged := localPortSpec{
		Port:    baseSpec.Port,
		AnyPort: baseSpec.AnyPort,
		Listen:  baseSpec.Listen || extraSpec.Listen,
		Connect: baseSpec.Connect || extraSpec.Connect,
	}
	g := base["grant"].(map[string]any)
	g["predicate"] = merged.toPredicateMap()
	return true
}

func rewriteLocalPortAuthoritySlice(items []any) ([]any, bool, error) {
	changed := false
	expanded := make([]map[string]any, 0, len(items))
	for _, raw := range items {
		dm, ok := raw.(map[string]any)
		if !ok {
			return nil, false, fmt.Errorf("authority delta must be an object")
		}
		rewritten, c, err := rewriteLocalPortDeltaMap(dm)
		if err != nil {
			return nil, false, err
		}
		if c {
			changed = true
		}
		expanded = append(expanded, rewritten...)
	}
	type portMergeKey struct {
		scope   string
		anyPort bool
		port    int
	}
	seenIdx := map[portMergeKey]int{}
	merged := make([]any, 0, len(expanded))
	for _, dm := range expanded {
		spec, ok := localPortSpecFromDeltaMap(dm)
		if !ok {
			merged = append(merged, dm)
			continue
		}
		scope := ""
		if g, _ := dm["grant"].(map[string]any); g != nil {
			scope, _ = g["scope"].(string)
		}
		mk := portMergeKey{scope: scope, anyPort: spec.AnyPort, port: spec.Port}
		if prevIdx, exists := seenIdx[mk]; exists {
			changed = true
			prev := merged[prevIdx].(map[string]any)
			mergeLocalPortDeltaMaps(prev, dm)
			continue
		}
		seenIdx[mk] = len(merged)
		merged = append(merged, dm)
	}
	return merged, changed, nil
}

func rewriteLocalPortOptionMap(opt map[string]any) (bool, error) {
	auth, _ := opt["authority"].([]any)
	if len(auth) == 0 {
		return false, nil
	}
	next, changed, err := rewriteLocalPortAuthoritySlice(auth)
	if err != nil {
		return false, err
	}
	if changed {
		opt["authority"] = next
	}
	return changed, nil
}

func rewriteLocalPortOptionJSON(raw []byte) ([]byte, bool, error) {
	var opt map[string]any
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if err := dec.Decode(&opt); err != nil || opt == nil {
		return nil, false, fmt.Errorf("option must be a JSON object")
	}
	changed, err := rewriteLocalPortOptionMap(opt)
	if err != nil || !changed {
		return raw, false, err
	}
	enc, err := json.Marshal(opt)
	return enc, true, err
}

func rewriteLocalPortCheckpointPayloadJSON(raw []byte) ([]byte, bool, error) {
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
	if subj, _ := plan["subject"].(map[string]any); subj != nil {
		if kind, _ := subj["kind"].(string); kind == "local_listen" || kind == "loopback_connect" {
			subj["kind"] = "local_port"
			changed = true
		}
	}
	options, _ := plan["options"].([]any)
	for _, item := range options {
		opt, ok := item.(map[string]any)
		if !ok {
			continue
		}
		c, err := rewriteLocalPortOptionMap(opt)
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

func rewriteLocalPortNativeAuthorityBody(body string) (string, string, bool, error) {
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
		c, err := rewriteLocalPortOptionMap(opt)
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
