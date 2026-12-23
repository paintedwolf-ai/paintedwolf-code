package scratchexport

import "context"

// Receipt describes a completed scratch export publication.
type Receipt struct {
	SavedPath         string      `json:"path"`
	RelPath           string      `json:"rel_path"`
	Format            Format      `json:"format"`
	Bytes             int64       `json:"bytes"`
	SHA256            string      `json:"sha256"`
	Complete          bool        `json:"complete"`
	Lines             *int64      `json:"lines,omitempty"`
	Rows              *int64      `json:"rows,omitempty"`
	OriginalTotal     *int64      `json:"original_total,omitempty"`
	ProducerTruncated bool        `json:"producer_truncated,omitempty"`
	ExportTruncated   bool        `json:"export_truncated,omitempty"`
	Continuation      any         `json:"continuation,omitempty"`
	FileVersion       FileVersion `json:"file_version"`
}

// ExportOutcome is the durable export summary attached to an invocation outcome
// (owned by CT06's invocation_outcomes contract without duplicating its schema).
// ResponseBody carries the bounded operation response (saved envelope with
// continuation/metadata/warnings, or bounded inline fallback with export_error)
// so same-occurrence replay preserves full fidelity without re-invoking the
// producer or turning a post-consumption export failure into a fresh rejection.
type ExportOutcome struct {
	Destination  string   `json:"destination"`
	Succeeded    bool     `json:"succeeded"`
	Receipt      *Receipt `json:"receipt,omitempty"`
	ResponseBody string   `json:"response_body,omitempty"`
	ErrorCode    string   `json:"error_code,omitempty"`
	ErrorDetail  string   `json:"error_detail,omitempty"`
}

// OutcomeRecorder persists the final export outcome alongside the originating
// invocation occurrence. Implementations are supplied by CT06's durable
// invocation_outcomes store.
type OutcomeRecorder interface {
	RecordExportOutcome(ctx context.Context, sessionID, invocationID string, outcome ExportOutcome) error
}

// OutcomeLookup is an optional interface implemented alongside OutcomeRecorder
// to answer same-occurrence replays without repeating producer execution or
// recreating a missing working copy.
type OutcomeLookup interface {
	LookupExportOutcome(ctx context.Context, sessionID, invocationID string) (ExportOutcome, bool, error)
}

// OperationWithExport pairs a completed operation's original outcome/handle
// with its export result so publication failure after operation completion
// never reports the operation itself as failed.
type OperationWithExport[T any] struct {
	Operation T
	Handle    string
	Export    ExportOutcome
}

// NewExportFailure constructs a typed ExportOutcome for a failed publication.
func NewExportFailure(dest string, err error) ExportOutcome {
	detail := ""
	if err != nil {
		detail = err.Error()
	}
	return ExportOutcome{
		Destination: dest,
		Succeeded:   false,
		ErrorCode:   ErrorCode(err).String(),
		ErrorDetail: detail,
	}
}

// NewExportSuccess constructs a typed ExportOutcome for a published receipt.
func NewExportSuccess(receipt Receipt) ExportOutcome {
	copyReceipt := receipt
	return ExportOutcome{
		Destination: receipt.SavedPath,
		Succeeded:   true,
		Receipt:     &copyReceipt,
	}
}
