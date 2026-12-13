package modelcall

import (
	"crypto/sha256"
	"encoding/json"
)

// populateWireBlockDigests stamps each WireBlockProvenance entry with the
// normalized SHA-256 digest and byte length of its actual serialized wire block
// (with only grammar-defined transport markers stripped). Coalesced blocks
// inside the same wire message receive their own per-block content digest so an
// edit to one coalesced source does not alter an unchanged neighbor's digest.
func populateWireBlockDigests(wire map[string]json.RawMessage, dialect WireDialect, blocks []WireBlockProvenance) {
	if len(blocks) == 0 || len(wire) == 0 {
		return
	}
	tools := extractNormalizedElements(wire, "tools", dialect, ModelInputTools)
	system := extractNormalizedElements(wire, "system", dialect, ModelInputSystem)
	msgBlocks, msgWhole := extractNormalizedMessageBlocks(wire, dialect)

	for i := range blocks {
		wb := &blocks[i]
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

func extractNormalizedElements(wire map[string]json.RawMessage, key string, dialect WireDialect, kind ModelInputKind) [][]byte {
	raw, ok := wire[key]
	if !ok {
		return nil
	}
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

func extractNormalizedMessageBlocks(wire map[string]json.RawMessage, dialect WireDialect) ([][][]byte, [][]byte) {
	raw, ok := wire["messages"]
	if !ok {
		raw, ok = wire["contents"]
	}
	if !ok {
		return nil, nil
	}
	var msgs []json.RawMessage
	if json.Unmarshal(raw, &msgs) != nil {
		return nil, nil
	}
	perMsg := make([][][]byte, len(msgs))
	whole := make([][]byte, len(msgs))
	for i, msgRaw := range msgs {
		var obj map[string]json.RawMessage
		if json.Unmarshal(msgRaw, &obj) != nil {
			if norm, ok := canonicalizeJSON(msgRaw); ok {
				whole[i] = norm
			}
			continue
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
					perMsg[i] = append(perMsg[i], norm)
				}
			}
		}
		if norm, ok := canonicalizeJSON(msgRaw); ok {
			whole[i] = norm
		}
	}
	return perMsg, whole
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
	}
	encoded, err := json.Marshal(obj)
	if err != nil {
		return nil
	}
	norm, _ := canonicalizeJSON(encoded)
	return norm
}

func canonicalizeJSON(raw []byte) ([]byte, bool) {
	var v any
	if json.Unmarshal(raw, &v) != nil {
		return nil, false
	}
	out, err := json.Marshal(v)
	if err != nil {
		return nil, false
	}
	return out, true
}
