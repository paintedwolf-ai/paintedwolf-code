package scratchexport

import (
	"encoding/json"
	"errors"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

// failureCauses is one error for every code ErrorCode can return.
var failureCauses = []error{
	ErrWriteNotAuthorized, ErrScratchUnavailable, ErrHostMetaUnavailable, ErrReservedPath, ErrSymlinkComponent,
	ErrParentMissing, ErrParentNotDirectory, ErrHardLinkTarget, ErrNonRegularTarget, ErrDestinationExists,
	ErrQuotaExceeded, ErrRecordTooLarge, ErrInvalidFormat, ErrProvenanceMismatch, ErrSessionMismatch,
	ErrOutcomePersistence, ErrRecordedExportFailed, ErrCleanupFailed, ErrInvalidDestination, ErrInterrupted,
}

// Every failure keeps the operation's result and carries its code with copy
// from that code's policy, for a finished and for a running operation.
func TestEveryFailureReplyCarriesItsPolicyCopy(t *testing.T) {
	codes := map[string]bool{}
	for _, cause := range failureCauses {
		code := ErrorCode(cause).String()
		codes[code] = true
		for _, result := range []string{`{"status":"ok"}`, "plain text"} {
			for completed, attach := range map[bool]func(string, string, error) string{true: AttachExportFailure, false: AttachPendingExportFailure} {
				var reply struct {
					Status string        `json:"status"`
					Result string        `json:"result"`
					Error  exportFailure `json:"export_error"`
				}
				testutil.FailErr(t, "decode reply", json.Unmarshal([]byte(attach(result, "out.json", errors.Join(cause, errors.New("/private/host/path")))), &reply))
				got := reply.Error
				if reply.Status != "ok" && reply.Result != result {
					t.Fatalf("%s lost the operation's result: %+v", code, reply)
				}
				if got.Code != code || got.Path != "@scratch/out.json" || got.OperationCompleted != completed || got.RerunOperation {
					t.Fatalf("%s: export_error = %+v", code, got)
				}
				if got.Detail == "" || got.Fix == "" {
					t.Fatalf("%s has no policy copy: %+v", code, got)
				}
			}
		}
	}
	if len(codes) != 20 {
		t.Fatalf("%d codes covered, want every scratch export code", len(codes))
	}
}
