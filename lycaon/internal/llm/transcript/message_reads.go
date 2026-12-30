package transcript

import (
	"crypto/sha256"
	"encoding/hex"

	"github.com/lycaon/lycaon/internal/toolpresentation"
	"github.com/lycaon/lycaon/pkg/api"
)

// messageStdoutDigest is the digest of the stdout a request presents from parts,
// for a command result whose receipt names worker messages. A compacted result
// can keep its whole ToolResult, so only the presented text counts.
func messageStdoutDigest(message api.Message, parts []api.MessageContentPart) string {
	result := message.ToolResult
	if message.Role != api.MessageRoleTool || message.Origin != api.MessageOriginTool || len(parts) != 1 || !commandReceiptBound(result) || result.CommandProgram.MessageReads == nil {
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

// DeliveredMessageReads lists what command results in a projected request carry
// of worker messages. A result counts only while the request presents the
// stdout its receipt describes.
func DeliveredMessageReads(messages []api.Message) []api.CommandMessageRead {
	var out []api.CommandMessageRead
	for _, message := range messages {
		digest := message.RequestAssembly.MessageStdoutDigest
		if digest != "" && digest == message.ToolResult.CommandProgram.MessageReads.StdoutDigest {
			out = append(out, message.ToolResult.CommandProgram.MessageReads.Messages...)
		}
	}
	return out
}
