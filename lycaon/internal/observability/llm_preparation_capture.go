package observability

import (
	"time"

	"github.com/lycaon/lycaon/pkg/api"
)

// LogLLMPreparation captures disposable context without recording a session task.
func LogLLMPreparation(providerID, model, sessionID string, messages []api.Message, tools []LLMToolCapture, elapsed time.Duration, errMsg string) {
	log := activeLLMCaptureLog()
	if log == nil {
		return
	}
	redactedMessages := RedactMessagesForCapture(messages)
	names, schemas := redactToolCaptures(tools)
	entry := llmCaptureEntry{
		Time: time.Now().UTC(), ProviderID: providerID, Model: model, Call: "prepare",
		SessionID: sessionID, DurationMs: elapsed.Milliseconds(), Error: RedactCaptureText(errMsg),
		ToolNames: names, Tools: schemas,
	}
	log.writeWithBodyRefs(func(refs *stagedBodyRefs) any {
		built := entry
		built.Messages = dedupeMessageBodies(redactedMessages, refs)
		built.Tools = dedupeToolCaptures(entry.Tools, refs)
		return built
	})
}
