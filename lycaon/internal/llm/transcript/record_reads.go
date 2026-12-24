package transcript

import (
	"crypto/sha256"
	"encoding/hex"

	"github.com/lycaon/lycaon/internal/toolpresentation"
	"github.com/lycaon/lycaon/pkg/api"
)

// recordStdoutDigest is the digest of the stdout a request presents from parts,
// for a command result whose receipt names records with read state. A compacted result
// can keep its whole ToolResult, so only the presented text counts.
func recordStdoutDigest(message api.Message, parts []api.MessageContentPart) string {
	result := message.ToolResult
	if message.Role != api.MessageRoleTool || message.Origin != api.MessageOriginTool || len(parts) != 1 || !commandReceiptBound(result) || result.CommandProgram.RecordReads == nil {
		return ""
	}
	_, body := resultHandles(message, parts[0].Content)
	state, _, ok := toolpresentation.DecodeCommandResult(body, result.CommandProgram)
	if !ok {
		return ""
	}
	stdout, _ := state.Streams()
	digest := sha256.Sum256([]byte(stdout))
	return hex.EncodeToString(digest[:])
}

// DeliveredRecordReads lists what command results in a projected request carry
// of records with read state. A result counts only while the request presents the
// stdout its receipt describes.
func DeliveredRecordReads(messages []api.Message) []api.CommandRecordRead {
	var out []api.CommandRecordRead
	for _, message := range messages {
		digest := message.RequestAssembly.RecordStdoutDigest
		if digest != "" && digest == message.ToolResult.CommandProgram.RecordReads.StdoutDigest {
			out = append(out, message.ToolResult.CommandProgram.RecordReads.Records...)
		}
	}
	return out
}
