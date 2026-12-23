package scratchexport

import (
	"context"
	"fmt"
)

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

// ExportOutcome is what an invocation's save_as did. ResponseBody is the reply
// the call gave, so a repeated call gives the same one without running again.
type ExportOutcome struct {
	Destination  string   `json:"destination"`
	Succeeded    bool     `json:"succeeded"`
	Receipt      *Receipt `json:"receipt,omitempty"`
	ResponseBody string   `json:"response_body,omitempty"`
	ErrorCode    string   `json:"error_code,omitempty"`
	ErrorDetail  string   `json:"error_detail,omitempty"`
}

func (o ExportOutcome) receipt() (Receipt, error) {
	if o.Succeeded && o.Receipt != nil {
		return *o.Receipt, nil
	}
	return Receipt{}, fmt.Errorf("%w: %s (%s)", ErrRecordedExportFailed, o.ErrorCode, o.ErrorDetail)
}

// OutcomeRecorder keeps the first outcome recorded for an invocation.
type OutcomeRecorder interface {
	RecordExportOutcome(ctx context.Context, sessionID, invocationID string, outcome ExportOutcome) error
}

// OutcomeLookup finds a recorded outcome, so a repeated call is answered from it.
type OutcomeLookup interface {
	LookupExportOutcome(ctx context.Context, sessionID, invocationID string) (ExportOutcome, bool, error)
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
