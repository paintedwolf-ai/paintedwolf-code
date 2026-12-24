package tooloutput

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/blobstore"
	"github.com/lycaon/lycaon/internal/bytebound"
	"github.com/lycaon/lycaon/internal/hostmarker"
	"github.com/lycaon/lycaon/internal/policycode"
)

// WireSpillOutcome describes the retained copy of a tool result.
type WireSpillOutcome struct {
	SpillPath      string
	RetainedSHA256 string
	Representation string
	Complete       bool
	SpillCapped    bool
	OriginalBytes  int
	SpillBytes     int
	RejectCode     policycode.Code
	RejectData     map[string]any
}

// ClassifyRetainedRepresentation returns the view representation ("json" or
// "text") and file extension ("json" or "txt") for retained screened bytes.
// Only a complete payload consisting of one valid whole JSON value uses .json.
func ClassifyRetainedRepresentation(payload string, complete bool) (representation, ext string) {
	if complete && json.Valid([]byte(payload)) {
		return "json", "json"
	}
	return "text", "txt"
}

// HasTruncationReceipt reports whether tool JSON already admits partial output.
func HasTruncationReceipt(content string) bool {
	_, body, _, ok := hostmarker.SplitToolJSONBody(content)
	if !ok {
		return false
	}
	var obj map[string]any
	if err := json.Unmarshal([]byte(body), &obj); err != nil {
		return false
	}
	if truncated, ok := obj["truncated"].(bool); ok && truncated {
		return true
	}
	if receipt, ok := obj["receipt"].(map[string]any); ok {
		if truncated, ok := receipt["truncated"].(bool); ok && truncated {
			return true
		}
	}
	banner, _ := obj["truncation_banner"].(string)
	return strings.Contains(banner, policycode.ToolSurveyByteClamped.String())
}

// IsStructuredToolJSON reports whether content carries a parseable JSON object body.
func IsStructuredToolJSON(content string) bool {
	_, _, _, ok := hostmarker.SplitToolJSONBody(content)
	return ok
}

// SpillToolOutput retains a result that is too long for its row at a content
// address. JSON is indented for paging; opaque text past the spill cap keeps
// its beginning.
func SpillToolOutput(ctx context.Context, hostDataDir string, content ScreenedOutput, maxSpillBytes int) WireSpillOutcome {
	body := content.String()
	out := writeSpill(ctx, WireSpillOutcome{OriginalBytes: len(body)}, hostDataDir, body, LineAddressableToolJSON(body), maxSpillBytes, false)
	if out.RejectCode.IsZero() && out.SpillPath == "" {
		out.RejectCode = policycode.ToolOutputSpillUnavailable
		out.RejectData = map[string]any{"bytes": len(body)}
	}
	return out
}

// TooLargeRejectData constructs the structured reject data for TOOL_RESULT_TOO_LARGE.
func TooLargeRejectData(bytes, cap int, reason string) map[string]any {
	return map[string]any{"bytes": bytes, "cap": cap, "reason": reason}
}

// SpillWholeToolOutput persists a tool wire body in full, line-addressable.
func SpillWholeToolOutput(ctx context.Context, hostDataDir string, content ScreenedOutput, maxSpillBytes int) WireSpillOutcome {
	body := content.String()
	return writeSpill(ctx, WireSpillOutcome{OriginalBytes: len(body)}, hostDataDir, body, LineAddressableToolJSON(body), maxSpillBytes, true)
}

// SpillWholeRaw persists a screened text body in full, byte-exact.
func SpillWholeRaw(ctx context.Context, hostDataDir string, content ScreenedOutput, maxSpillBytes int) WireSpillOutcome {
	body := content.String()
	return writeSpill(ctx, WireSpillOutcome{OriginalBytes: len(body)}, hostDataDir, body, body, maxSpillBytes, true)
}

// LineAddressableToolJSON indents the JSON payload while preserving its envelope.
func LineAddressableToolJSON(content string) string {
	prefix, jsonBody, suffix, ok := hostmarker.SplitToolJSONBody(content)
	if !ok {
		return content
	}
	var indented bytes.Buffer
	if err := json.Indent(&indented, []byte(jsonBody), "", "  "); err != nil {
		return content
	}
	return prefix + indented.String() + suffix
}

// writeSpill retains renderings without aliasing partial and complete bodies.
func writeSpill(ctx context.Context, out WireSpillOutcome, hostDataDir, body, payload string, maxSpillBytes int, requireWhole bool) WireSpillOutcome {
	hostDataDir = strings.TrimSpace(hostDataDir)
	if hostDataDir == "" {
		return out
	}
	// The cap is judged on the body; a rendering that would not fit falls back
	// to the body itself.
	if len(payload) > EffectiveMaxSpillFileBytes(maxSpillBytes) {
		payload = body
	}
	spillPayload, capped, reject := spillPayloadForWrite(payload, maxSpillBytes, requireWhole)
	if reject {
		out.RejectCode = policycode.ToolOutputSpillCapExceeded
		out.RejectData = map[string]any{
			"bytes": len(body),
			"cap":   EffectiveMaxSpillFileBytes(maxSpillBytes),
		}
		return out
	}
	out.SpillCapped = capped
	out.Complete = !capped
	out.SpillBytes = len(spillPayload)
	sum := sha256.Sum256([]byte(spillPayload))
	out.RetainedSHA256 = hex.EncodeToString(sum[:])
	out.Representation, _ = ClassifyRetainedRepresentation(spillPayload, out.Complete)
	relPath := ToolOutputSpillRelPath(body)
	if capped {
		// A partial rendering gets its own address, so it cannot replace a retained full body.
		relPath = ToolOutputSpillRelPath(spillPayload)
	}

	// Spill writes are streamed, atomic, and mode 0600.
	store := blobstore.Store{Root: hostDataDir}
	bound := bytebound.Materialization(EffectiveMaxSpillFileBytes(maxSpillBytes))
	if _, err := store.PutAt(ctx, relPath, strings.NewReader(spillPayload), bound); err != nil {
		return out
	}
	out.SpillPath = relPath
	return out
}

// DiskPath joins a host-data-relative wire spill path onto hostDataDir.
func DiskPath(hostDataDir, wireRel string) string {
	return filepath.Join(strings.TrimSpace(hostDataDir), filepath.FromSlash(strings.TrimSpace(wireRel)))
}

// WriteAdvisoryDetailBlob writes screened advisory overflow detail to the
// project's content-addressed spill blobstore and returns its relative path
// and lowercase SHA-256 hex digest for CT05 outputviews publication.
func WriteAdvisoryDetailBlob(ctx context.Context, hostDataDir string, content ScreenedOutput) (relPath, sha256Hex string, err error) {
	payload := content.String()
	sum := sha256.Sum256([]byte(payload))
	sha256Hex = hex.EncodeToString(sum[:])
	relPath = ToolOutputSpillRelPath(payload)
	store := blobstore.Store{Root: strings.TrimSpace(hostDataDir)}
	bound := bytebound.Materialization(EffectiveMaxSpillFileBytes(0))
	if _, err := store.PutAt(ctx, relPath, strings.NewReader(payload), bound); err != nil {
		return "", "", err
	}
	return relPath, sha256Hex, nil
}

// RemoveSpillBefore reclaims a settled tool-output body.
func RemoveSpillBefore(hostDataDir, wireRel string, cutoff time.Time) (bool, error) {
	wireRel = filepath.ToSlash(strings.TrimSpace(wireRel))
	if !strings.HasPrefix(wireRel, ToolOutputSpillDir+"/") || !IsAgentWireSpillRel(wireRel) {
		return false, nil
	}
	return (blobstore.Store{Root: strings.TrimSpace(hostDataDir)}).RemoveAtBefore(wireRel, cutoff)
}

// RenewSpillGrace restarts reclamation's grace for a settled tool-output body
// whose path was just handed out. Its bytes and address stay the same.
func RenewSpillGrace(hostDataDir, wireRel string, now time.Time) error {
	wireRel = filepath.ToSlash(strings.TrimSpace(wireRel))
	if !strings.HasPrefix(wireRel, ToolOutputSpillDir+"/") || !IsAgentWireSpillRel(wireRel) {
		return nil
	}
	return os.Chtimes(DiskPath(hostDataDir, wireRel), now, now)
}

func spillPayloadForWrite(content string, maxSpillBytes int, requireWhole bool) (payload string, capped, reject bool) {
	cap := EffectiveMaxSpillFileBytes(maxSpillBytes)
	if len(content) <= cap {
		return content, false, false
	}
	if requireWhole || IsStructuredToolJSON(content) {
		return "", false, true
	}
	return CapSpillBytes(content, maxSpillBytes), true, false
}
