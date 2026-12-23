package transcript

import (
	"crypto/sha256"
	"encoding/hex"

	"github.com/lycaon/lycaon/internal/toolpresentation"
	"github.com/lycaon/lycaon/pkg/api"
)

// DeliveredMessageReads lists what command results in a request carry of worker
// messages. A result counts only while its stdout is the stdout its receipt
// describes, so one that was cut, projected or compacted carries nothing.
func DeliveredMessageReads(messages []api.Message) []api.CommandMessageRead {
	var out []api.CommandMessageRead
	for _, message := range messages {
		result := message.ToolResult
		if message.Role != api.MessageRoleTool || message.Origin != api.MessageOriginTool || !commandReceiptBound(result) || result.CommandProgram.MessageReads == nil {
			continue
		}
		content := message.Content
		if message.RequestAssembly.ModelProjected {
			content = result.Content
		}
		_, body := resultHandles(message, content)
		state, _, ok := toolpresentation.DecodeCommandResult(body, result.CommandProgram)
		if !ok {
			continue
		}
		stdout, _ := state.Streams()
		digest := sha256.Sum256([]byte(stdout))
		if hex.EncodeToString(digest[:]) == result.CommandProgram.MessageReads.StdoutDigest {
			out = append(out, result.CommandProgram.MessageReads.Messages...)
		}
	}
	return out
}
