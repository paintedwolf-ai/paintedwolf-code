package pyhttpfixture

import "github.com/lycaon/lycaon/internal/toolrejection"

// WorkerHTTPFailure is the bundled Python owner's frozen terminal observation.
// TestWorkerHTTPFailureMatchesPythonOwner compares all fields with the owner.
func WorkerHTTPFailure() *toolrejection.ToolReject {
	return &toolrejection.ToolReject{
		Code: "HTTP_REQUEST_FAILED",
		Data: map[string]any{
			"execution_id": "worker-execution", "tool": "command", "python_guest": true, "runtime_kind": "native-aot",
			"reason": "response ended before completion", "exit_code": 1, "prior_completed_effects": 0,
			"stopped_operation_id": "request-1", "stopped_operation": "http.request",
			"python_http_request": true, "rejection_reason": "response ended before completion",
		},
	}
}
