package providerwire

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"sort"
	"strconv"
	"strings"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/pkg/literaljson"
)

func CloneMetadata(src map[string]any) map[string]any {
	if len(src) == 0 {
		return nil
	}
	dst := make(map[string]any, len(src))
	for k, v := range src {
		dst[k] = v
	}
	return dst
}

// StreamTool accumulates one tool call's stream deltas.
type StreamTool struct {
	ID           string
	WireID       string
	Name         string
	Args         strings.Builder
	ExtraContent map[string]any
}

// ToolArgsParseOutcome classifies raw tool-call argument text at the decoder boundary.
const (
	ToolArgsOutcomeObject      = "object"
	ToolArgsOutcomeEmptyObject = "empty_object"
	ToolArgsOutcomeAbsent      = "absent"
	ToolArgsOutcomeNull        = "null"
	ToolArgsOutcomeTruncated   = "truncated"
	ToolArgsOutcomeMalformed   = "malformed"
	ToolArgsOutcomePartial     = "partial"
)

// DecodeToolCallArguments parses raw wire argument text while keeping absent text,
// JSON null, literal empty objects, truncated JSON, and malformed JSON distinct.
func DecodeToolCallArguments(raw string, lengthCapped, done bool) (args map[string]any, truncated, malformed bool, outcome string) {
	if raw == "" {
		return nil, false, false, ToolArgsOutcomeAbsent
	}
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		switch {
		case lengthCapped:
			return nil, true, false, ToolArgsOutcomeTruncated
		case done:
			return nil, false, true, ToolArgsOutcomeMalformed
		default:
			return nil, false, false, ToolArgsOutcomePartial
		}
	}
	if trimmed == "null" {
		if done {
			return nil, false, true, ToolArgsOutcomeNull
		}
		return nil, false, false, ToolArgsOutcomeNull
	}
	if done {
		hasDup, syntaxErr := scanJSONDuplicateKeys([]byte(trimmed))
		if hasDup {
			return nil, false, true, ToolArgsOutcomeMalformed
		}
		if syntaxErr != nil {
			if lengthCapped {
				return nil, true, false, ToolArgsOutcomeTruncated
			}
			return nil, false, true, ToolArgsOutcomeMalformed
		}
	}
	args, err := decodeObjectPreservingLargeInts([]byte(trimmed))
	if err != nil {
		switch {
		case lengthCapped:
			return nil, true, false, ToolArgsOutcomeTruncated
		case done:
			// Complete arguments require valid JSON.
			return nil, false, true, ToolArgsOutcomeMalformed
		default:
			return nil, false, false, ToolArgsOutcomePartial
		}
	}
	if args == nil {
		if done {
			return nil, false, true, ToolArgsOutcomeNull
		}
		return nil, false, false, ToolArgsOutcomeNull
	}
	if len(args) == 0 {
		return args, false, false, ToolArgsOutcomeEmptyObject
	}
	return args, false, false, ToolArgsOutcomeObject
}

// DecodeUniqueJSONObject decodes a JSON object while rejecting duplicate object
// keys at any nesting level before lossy map unmarshaling and preserving exact
// integers at or above 2^53 as json.Number.
func DecodeUniqueJSONObject(raw []byte) (map[string]any, bool) {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return nil, false
	}
	if JSONHasDuplicateKeys([]byte(trimmed)) {
		return nil, true
	}
	out, err := decodeObjectPreservingLargeInts([]byte(trimmed))
	if err != nil {
		return nil, true
	}
	return out, false
}

const maxSafeFloat64Int = (1 << 53) - 1

func decodeObjectPreservingLargeInts(raw []byte) (map[string]any, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var val any
	if err := dec.Decode(&val); err != nil {
		return nil, err
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, fmt.Errorf("unexpected trailing JSON token")
	}
	if val == nil {
		return nil, nil
	}
	obj, ok := val.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("JSON value is not an object")
	}
	norm, err := normalizeWireNumbers(obj)
	if err != nil {
		return nil, err
	}
	return norm.(map[string]any), nil
}

// normalizeWireNumbers converts safe numbers to float64 for existing tools,
// keeps integers >= 2^53, int64 overflows, and precision-losing or near-integer
// decimal/exponent tokens as exact json.Number, and rejects float64 overflows.
func normalizeWireNumbers(v any) (any, error) {
	switch tv := v.(type) {
	case map[string]any:
		for k, val := range tv {
			norm, err := normalizeWireNumbers(val)
			if err != nil {
				return nil, err
			}
			tv[k] = norm
		}
		return tv, nil
	case []any:
		for i, val := range tv {
			norm, err := normalizeWireNumbers(val)
			if err != nil {
				return nil, err
			}
			tv[i] = norm
		}
		return tv, nil
	case json.Number:
		return normalizeWireNumber(tv)
	default:
		return v, nil
	}
}

func normalizeWireNumber(tv json.Number) (any, error) {
	s := tv.String()
	if !strings.ContainsAny(s, ".eE") {
		if n, err := tv.Int64(); err == nil {
			if n >= -maxSafeFloat64Int && n <= maxSafeFloat64Int {
				return float64(n), nil
			}
			return tv, nil
		}
		// Reject float64 overflow (e.g. > 1e308) as malformed; keep smaller
		// int64 overflows as json.Number so integer validators reject them.
		if f, err := tv.Float64(); err != nil || math.IsNaN(f) || math.IsInf(f, 0) {
			return nil, fmt.Errorf("numeric overflow %q", s)
		}
		return tv, nil
	}
	f, err := tv.Float64()
	if err != nil || math.IsNaN(f) || math.IsInf(f, 0) {
		return nil, fmt.Errorf("numeric overflow %q", s)
	}
	if f != math.Trunc(f) {
		return f, nil
	}
	if math.Abs(f) > float64(maxSafeFloat64Int) || !isExactDecimalInteger(s) {
		return tv, nil
	}
	return f, nil
}

func isExactDecimalInteger(s string) bool {
	if s == "" {
		return false
	}
	if s[0] == '-' || s[0] == '+' {
		s = s[1:]
	}
	mantissa := s
	exp := 0
	if idx := strings.IndexAny(s, "eE"); idx >= 0 {
		mantissa = s[:idx]
		e, err := strconv.Atoi(s[idx+1:])
		if err != nil {
			return false
		}
		exp = e
	}
	intPart, fracPart, _ := strings.Cut(mantissa, ".")
	digits := intPart + fracPart
	decPos := len(intPart) + exp
	for i := range len(digits) {
		if i >= decPos && digits[i] != '0' {
			return false
		}
	}
	return true
}

// RawSizedJSONObject binds a decoded JSON object to its exact original raw
// UTF-8 byte length on the individual tool call, without global side tables or
// ID lookups. It marshals transparently as the underlying JSON object.
type RawSizedJSONObject struct {
	Object   map[string]any
	RawBytes int
}

// MarshalJSON encodes the underlying decoded object transparently.
func (r RawSizedJSONObject) MarshalJSON() ([]byte, error) {
	return json.Marshal(r.Object)
}

// RawJSONObject exposes the decoded map and exact original raw byte length to
// host validators without creating package import cycles.
func (r RawSizedJSONObject) RawJSONObject() (map[string]any, int) {
	return r.Object, r.RawBytes
}

// AttachRawFieldSize binds the exact original UTF-8 byte length of a top-level
// object field directly onto args[field] when present and valid.
func AttachRawFieldSize(args map[string]any, raw []byte, field string) {
	if args == nil {
		return
	}
	obj, ok := args[field].(map[string]any)
	if !ok || obj == nil {
		return
	}
	if n := RawTopLevelFieldBytes(raw, field); n > 0 {
		args[field] = RawSizedJSONObject{Object: obj, RawBytes: n}
	}
}

// RawTopLevelFieldBytes returns the exact original UTF-8 byte length of a
// top-level JSON object field's value (excluding outer wrapper and surrounding
// whitespace, while preserving internal whitespace and escapes), or 0 if absent.
func RawTopLevelFieldBytes(raw []byte, field string) int {
	var top map[string]json.RawMessage
	if err := json.Unmarshal(raw, &top); err != nil {
		return 0
	}
	val, ok := top[field]
	if !ok {
		return 0
	}
	return len(bytes.TrimSpace(val))
}

// JSONHasDuplicateKeys reports whether raw JSON contains duplicate object keys
// at any nesting level (or malformed JSON structure).
func JSONHasDuplicateKeys(raw []byte) bool {
	hasDup, syntaxErr := scanJSONDuplicateKeys(raw)
	return hasDup || syntaxErr != nil
}

func scanJSONDuplicateKeys(raw []byte) (hasDup bool, syntaxErr error) {
	dec := json.NewDecoder(strings.NewReader(string(raw)))
	return scanDuplicateKeys(dec)
}

func scanDuplicateKeys(dec *json.Decoder) (bool, error) {
	tok, err := dec.Token()
	if err != nil {
		return false, err
	}
	delim, ok := tok.(json.Delim)
	if !ok {
		return false, nil
	}
	switch delim {
	case '{':
		seen := make(map[string]struct{})
		for dec.More() {
			keyTok, err := dec.Token()
			if err != nil {
				return false, err
			}
			key, ok := keyTok.(string)
			if !ok {
				return false, fmt.Errorf("expected string key")
			}
			if _, dup := seen[key]; dup {
				return true, nil
			}
			seen[key] = struct{}{}
			dup, err := scanDuplicateKeys(dec)
			if dup || err != nil {
				return dup, err
			}
		}
		_, err := dec.Token()
		return false, err
	case '[':
		for dec.More() {
			dup, err := scanDuplicateKeys(dec)
			if dup || err != nil {
				return dup, err
			}
		}
		_, err := dec.Token()
		return false, err
	default:
		return false, nil
	}
}

// RawArgumentsDigest returns a bounded SHA-256 hex digest of raw argument text.
func RawArgumentsDigest(raw string) string {
	if raw == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(raw))
	return fmt.Sprintf("%x", sum[:8])
}

// CollectToolCalls materializes accumulated stream deltas.
func CollectToolCalls(acc map[int]*StreamTool, lengthCapped, done bool) []api.ToolCall {
	calls, _ := CollectToolCallsWithDiagnostics(acc, lengthCapped, done)
	return calls
}

// CollectToolCallsWithDiagnostics materializes accumulated stream deltas and
// returns per-call bounded decode diagnostics scoped to this response.
func CollectToolCallsWithDiagnostics(acc map[int]*StreamTool, lengthCapped, done bool) ([]api.ToolCall, map[string]toolcontract.ToolCallArgsDiagnostic) {
	if len(acc) == 0 {
		return nil, nil
	}
	indices := make([]int, 0, len(acc))
	for i := range acc {
		indices = append(indices, i)
	}
	sort.Ints(indices)
	out := make([]api.ToolCall, 0, len(indices))
	var diags map[string]toolcontract.ToolCallArgsDiagnostic
	if done {
		diags = make(map[string]toolcontract.ToolCallArgsDiagnostic, len(indices))
	}
	for _, i := range indices {
		slot := acc[i]
		raw := slot.Args.String()
		args, truncated, malformed, outcome := DecodeToolCallArguments(raw, lengthCapped, done)
		tc := api.ToolCall{
			ID:            slot.ID,
			WireID:        slot.WireID,
			Name:          slot.Name,
			Args:          args,
			ArgsTruncated: truncated,
			ArgsMalformed: malformed,
			ExtraContent:  CloneMetadata(slot.ExtraContent),
		}
		if truncated {
			tc.SetTruncatedArgsBytes(len(raw))
		}
		if !malformed && strings.TrimSpace(slot.Name) == "recall" {
			AttachRawFieldSize(args, []byte(raw), "record")
		}
		if done && tc.ID != "" {
			diags[tc.ID] = toolcontract.ToolCallArgsDiagnostic{
				RawBytes:     len(raw),
				ParseOutcome: outcome,
				RawDigest:    RawArgumentsDigest(raw),
			}
		}
		out = append(out, tc)
	}
	return out, diags
}

// NewToolCallID generates a compact host id independent of provider-local counters.
func NewToolCallID() string {
	return "call_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:8]
}

func ToolArgs(args map[string]any) map[string]any {
	if args == nil {
		return map[string]any{}
	}
	return args
}

func ToolCallArgumentsJSON(args map[string]any) string {
	raw, err := literaljson.Marshal(ToolArgs(args))
	if err != nil {
		return "{}"
	}
	return string(raw)
}

// ToolCallPairs binds host result identities to the IDs offered on this wire.
type ToolCallPairs map[string]string

func (p ToolCallPairs) Add(call api.ToolCall, roundTrip bool) string {
	id := call.ID
	if roundTrip && call.WireID != "" {
		id = call.WireID
	}
	p[call.ID] = id
	return id
}

const alphanumeric62 = "0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz"

// IsAlphanumeric9ToolCallID reports whether id is strictly 9 ASCII alphanumeric characters.
func IsAlphanumeric9ToolCallID(id string) bool {
	if len(id) != 9 {
		return false
	}
	for i := 0; i < 9; i++ {
		c := id[i]
		if (c < '0' || c > '9') && (c < 'A' || c > 'Z') && (c < 'a' || c > 'z') {
			return false
		}
	}
	return true
}

// NormalizeAlphanumeric9ToolCallID returns id when it is already 9 ASCII alphanumeric
// characters, or a deterministic 9-character base62 digest otherwise.
func NormalizeAlphanumeric9ToolCallID(id string) string {
	trimmed := strings.TrimSpace(id)
	if IsAlphanumeric9ToolCallID(trimmed) {
		return trimmed
	}
	return hashAlphanumeric9(trimmed)
}

func hashAlphanumeric9(seed string) string {
	sum := sha256.Sum256([]byte(seed))
	var out [9]byte
	for i := range out {
		val := binary.BigEndian.Uint16(sum[i*2 : i*2+2])
		out[i] = alphanumeric62[int(val)%len(alphanumeric62)]
	}
	return string(out[:])
}

// AddAlphanumeric9 binds a tool call to a 9-character ASCII alphanumeric wire identity.
func (p ToolCallPairs) AddAlphanumeric9(call api.ToolCall) string {
	candidate := strings.TrimSpace(call.WireID)
	if candidate == "" {
		candidate = strings.TrimSpace(call.ID)
	}
	wireID := NormalizeAlphanumeric9ToolCallID(candidate)
	for suffix := 1; p.hasWireID(wireID, call.ID); suffix++ {
		wireID = hashAlphanumeric9(fmt.Sprintf("%s#%d", candidate, suffix))
	}
	key := call.ID
	if key == "" {
		key = fmt.Sprintf("_anon_%d", len(p))
	}
	p[key] = wireID
	return wireID
}

func (p ToolCallPairs) hasWireID(wireID, hostID string) bool {
	for k, v := range p {
		if v == wireID && (hostID == "" || k != hostID) {
			return true
		}
	}
	return false
}

func (p ToolCallPairs) Take(result *api.ToolResult) (string, bool) {
	if result == nil || result.ToolCallID == "" {
		return "", false
	}
	id, ok := p[result.ToolCallID]
	delete(p, result.ToolCallID)
	return id, ok && id != ""
}
