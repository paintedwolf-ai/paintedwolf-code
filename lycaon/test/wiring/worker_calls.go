package wiring

import (
	"github.com/lycaon/lycaon/internal/llm"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/pkg/api"
)

// WorkerStart is the command with which a model starts a worker.
func WorkerStart(id string, columns map[string]any) api.ToolCall {
	return RecordInsert(id, recordrelations.Workers, columns)
}

// MockWorkerStart is the same command for a mocked model.
func MockWorkerStart(id string, columns map[string]any) llm.MockToolCall {
	call := WorkerStart(id, columns)
	return llm.MockToolCall{ID: call.ID, Name: call.Name, Args: call.Args}
}
