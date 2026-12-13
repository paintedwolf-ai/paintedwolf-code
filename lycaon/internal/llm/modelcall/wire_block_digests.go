package modelcall

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
)

// populateWireBlockDigests stamps each WireBlockProvenance entry with the
// normalized SHA-256 digest, role, and byte length of its actual serialized wire
// block (with only grammar-defined transport markers stripped, preserving exact
// JSON numbers and model-visible envelope fields like role/tool_call_id/name).
func populateWireBlockDigests(wire map[string]json.RawMessage, dialect WireDialect, blocks []WireBlockProvenance) {
	if len(blocks) == 0 || len(wire) == 0 {
		return
	}
	tools := extractNormalizedTools(wire, dialect)
	system := extractNormalizedSystem(wire, dialect)
	msgBlocks, msgWhole, msgRoles := extractNormalizedMessageBlocks(wire, dialect)

	for i := range blocks {
		wb := &blocks[i]
		if wb.Section == ModelInputMessage && wb.MessageIndex >= 0 && wb.MessageIndex < len(msgRoles) && wb.Role == "" {
			wb.Role = msgRoles[wb.MessageIndex]
		}
		if wb.ContentDigest != ([sha256.Size]byte{}) && wb.ByteLen > 0 {
			continue
		}
		var payload []byte
		switch wb.Section {
		case ModelInputTools:
			if wb.BlockIndex >= 0 && wb.BlockIndex < len(tools) {
				payload = tools[wb.BlockIndex]
			}
		case ModelInputSystem:
			if wb.BlockIndex >= 0 && wb.BlockIndex < len(system) {
				payload = system[wb.BlockIndex]
			}
		case ModelInputMessage:
			if wb.MessageIndex >= 0 && wb.MessageIndex < len(msgBlocks) {
				if wb.BlockIndex >= 0 && wb.BlockIndex < len(msgBlocks[wb.MessageIndex]) {
					payload = msgBlocks[wb.MessageIndex][wb.BlockIndex]
				} else if wb.MessageIndex < len(msgWhole) {
					payload = msgWhole[wb.MessageIndex]
				}
			}
		}
		if len(payload) > 0 {
			wb.ContentDigest = sha256.Sum256(payload)
			wb.ByteLen = len(payload)
		}
	}
}

func extractNormalizedTools(wire map[string]json.RawMessage, dialect WireDialect) [][]byte {
	if raw, ok := wire["tools"]; ok {
		if dialect == WireDialectVertexExpress {
			var groups []struct {
				FunctionDeclarations []json.RawMessage `json:"functionDeclarations"`
			}
			if json.Unmarshal(raw, &groups) == nil {
				var out [][]byte
				for _, g := range groups {
					for _, decl := range g.FunctionDeclarations {
						if norm, ok := canonicalizeJSON(decl); ok {
							out = append(out, norm)
						}
					}
				}
				if len(out) > 0 {
					return out
				}
			}
		}
		return extractNormalizedArray(raw, dialect, ModelInputTools)
	}
	if tcRaw, ok := wire["toolConfig"]; ok {
		var tc map[string]json.RawMessage
		if json.Unmarshal(tcRaw, &tc) == nil {
			if raw, ok := tc["tools"]; ok {
				return extractNormalizedArray(raw, dialect, ModelInputTools)
			}
		}
	}
	return nil
}

func extractNormalizedSystem(wire map[string]json.RawMessage, dialect WireDialect) [][]byte {
	if raw, ok := wire["system"]; ok {
		return extractNormalizedArray(raw, dialect, ModelInputSystem)
	}
	if siRaw, ok := wire["systemInstruction"]; ok {
		var si map[string]json.RawMessage
		if json.Unmarshal(siRaw, &si) == nil {
			if partsRaw, ok := si["parts"]; ok {
				return extractNormalizedArray(partsRaw, dialect, ModelInputSystem)
			}
		}
		if norm, ok := canonicalizeJSON(siRaw); ok {
			return [][]byte{norm}
		}
	}
	return nil
}

func extractNormalizedArray(raw json.RawMessage, dialect WireDialect, kind ModelInputKind) [][]byte {
	var arr []json.RawMessage
	if json.Unmarshal(raw, &arr) == nil {
		out := make([][]byte, 0, len(arr))
		for _, elem := range arr {
			norm := stripElementTransportMarkers(elem, dialect, kind)
			if norm == nil {
				continue
			}
			out = append(out, norm)
		}
		return out
	}
	if norm, ok := canonicalizeJSON(raw); ok {
		return [][]byte{norm}
	}
	return nil
}

func extractNormalizedMessageBlocks(wire map[string]json.RawMessage, dialect WireDialect) ([][][]byte, [][]byte, []string) {
	raw, ok := wire["messages"]
	if !ok {
		raw, ok = wire["contents"]
	}
	if !ok {
		return nil, nil, nil
	}
	var msgs []json.RawMessage
	if json.Unmarshal(raw, &msgs) != nil {
		return nil, nil, nil
	}
	perMsg := make([][][]byte, len(msgs))
	whole := make([][]byte, len(msgs))
	roles := make([]string, len(msgs))
	for i, msgRaw := range msgs {
		var obj map[string]json.RawMessage
		if json.Unmarshal(msgRaw, &obj) != nil {
			if norm, ok := canonicalizeJSON(msgRaw); ok {
				whole[i] = norm
			}
			continue
		}
		var role string
		if roleRaw, hasRole := obj["role"]; hasRole {
			_ = json.Unmarshal(roleRaw, &role)
		}
		roles[i] = role

		// Capture model-visible message envelope fields (role, name, tool_call_id, tool_calls)
		// alongside each content part so changing role or sibling fields always changes the digest.
		envelope := make(map[string]json.RawMessage, 4)
		for _, k := range []string{"role", "name", "tool_call_id", "tool_calls"} {
			if v, ok := obj[k]; ok {
				envelope[k] = v
			}
		}

		contentKey := "content"
		if _, hasParts := obj["parts"]; hasParts {
			contentKey = "parts"
		}
		if cRaw, has := obj[contentKey]; has {
			var parts []json.RawMessage
			if json.Unmarshal(cRaw, &parts) == nil {
				for _, part := range parts {
					norm := stripElementTransportMarkers(part, dialect, ModelInputMessage)
					if norm == nil {
						continue
					}
					framed := wrapPartWithEnvelope(envelope, norm)
					perMsg[i] = append(perMsg[i], framed)
				}
			}
		}
		if norm, ok := canonicalizeJSON(msgRaw); ok {
			whole[i] = norm
		}
	}
	return perMsg, whole, roles
}

func wrapPartWithEnvelope(envelope map[string]json.RawMessage, partJSON []byte) []byte {
	if len(envelope) == 0 {
		return partJSON
	}
	framed := make(map[string]json.RawMessage, len(envelope)+1)
	for k, v := range envelope {
		framed[k] = v
	}
	framed["__part"] = json.RawMessage(partJSON)
	encoded, err := json.Marshal(framed)
	if err != nil {
		return partJSON
	}
	norm, ok := canonicalizeJSON(encoded)
	if !ok {
		return partJSON
	}
	return norm
}

func stripElementTransportMarkers(raw json.RawMessage, dialect WireDialect, kind ModelInputKind) []byte {
	var obj map[string]json.RawMessage
	if json.Unmarshal(raw, &obj) != nil {
		norm, _ := canonicalizeJSON(raw)
		return norm
	}
	switch dialect {
	case WireDialectAnthropic:
		delete(obj, "cache_control")
	case WireDialectOpenAICompat:
		if kind == ModelInputMessage {
			delete(obj, "cache_control")
			delete(obj, "prompt_cache_breakpoint")
		}
	case WireDialectBedrock:
		if _, isCP := obj["cachePoint"]; isCP && len(obj) == 1 {
			return nil
		}
	case WireDialectUnknown, WireDialectVertexExpress, WireDialectOllama:
	}
	encoded, err := json.Marshal(obj)
	if err != nil {
		return nil
	}
	norm, _ := canonicalizeJSON(encoded)
	return norm
}

func canonicalizeJSON(raw []byte) ([]byte, bool) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var v any
	if dec.Decode(&v) != nil {
		return nil, false
	}
	out, err := json.Marshal(v)
	if err != nil {
		return nil, false
	}
	return out, true
}

// CanonicalMessageDigest returns the SHA-256 digest of a serialized wire
// message using the same JSON canonicalization as populateWireBlockDigests.
func CanonicalMessageDigest(msg any) [sha256.Size]byte {
	raw, err := json.Marshal(msg)
	if err != nil {
		return [sha256.Size]byte{}
	}
	norm, ok := canonicalizeJSON(raw)
	if !ok {
		return [sha256.Size]byte{}
	}
	return sha256.Sum256(norm)
}

// CanonicalPartDigest returns the SHA-256 digest of a single content part
// wrapped with its message envelope using the same framing and canonicalization
// as populateWireBlockDigests.
func CanonicalPartDigest(envelope map[string]any, part any) [sha256.Size]byte {
	partRaw, err := json.Marshal(part)
	if err != nil {
		return [sha256.Size]byte{}
	}
	partNorm, ok := canonicalizeJSON(partRaw)
	if !ok {
		return [sha256.Size]byte{}
	}
	envRaw := make(map[string]json.RawMessage, len(envelope))
	for k, v := range envelope {
		if b, err := json.Marshal(v); err == nil {
			envRaw[k] = json.RawMessage(b)
		}
	}
	framed := wrapPartWithEnvelope(envRaw, partNorm)
	return sha256.Sum256(framed)
}
