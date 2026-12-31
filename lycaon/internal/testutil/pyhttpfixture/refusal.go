package pyhttpfixture

import (
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/toolrejection"
)

// WorkerHTTPFailure is the direct Python owner's frozen terminal observation.
// TestWorkerHTTPFailureMatchesPythonOwner compares all fields with the owner.
func WorkerHTTPFailure() *toolrejection.ToolReject {
	return &toolrejection.ToolReject{
		Code: policycode.HttpRequestFailed,
		Data: map[string]any{
			"tool": "python", "python_guest": true, "runtime_kind": "native-aot",
			"execution_id": "worker-execution", "exit_code": 1,
			"stopped_operation_id": "request-1", "stopped_operation": "http.request",
			"python_http_request": true, "rejection_reason": "response ended before completion",
			"command_execution": "observed", "program_executed_children": int64(1),
			"program_completed_effects": int64(0), "program_uncertain_effects": int64(0),
		},
	}
}
