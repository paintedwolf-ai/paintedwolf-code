package pythonevidence

import (
	"bytes"
	"context"
	"encoding/json"
	"strconv"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/pagecursor"
	"github.com/lycaon/lycaon/internal/pythonruntime"
	"github.com/lycaon/lycaon/internal/runematch"
	"github.com/lycaon/lycaon/pkg/api"
)

const pythonReceiptSearchRows = 8192

type pythonReceiptSearchPos struct {
	Row, Column int
}

var pythonReceiptSearchPages = pagecursor.For[pythonReceiptSearchPos]("python_receipt_document_search")

// ReceiptDocumentCounts summarizes entry and omitted counts for the program row.
type ReceiptDocumentCounts struct {
	Reads                 int `json:"reads"`
	ReadsOmitted          int `json:"reads_omitted,omitempty"`
	Changes               int `json:"changes"`
	ChangesOmitted        int `json:"changes_omitted,omitempty"`
	Conflicts             int `json:"conflicts"`
	ConflictsOmitted      int `json:"conflicts_omitted,omitempty"`
	FailedAttempts        int `json:"failed_attempts"`
	FailedAttemptsOmitted int `json:"failed_attempts_omitted,omitempty"`
	Refusals              int `json:"refusals"`
	RefusalsOmitted       int `json:"refusals_omitted,omitempty"`
	Network               int `json:"network"`
	NetworkOmitted        int `json:"network_omitted,omitempty"`
}

type pythonProgramRow struct {
	Type            string                      `json:"type"`
	Kind            string                      `json:"kind"`
	ExecutionID     string                      `json:"execution_id"`
	CallID          string                      `json:"call_id,omitempty"`
	SessionID       string                      `json:"session_id"`
	Actor           string                      `json:"actor"`
	View            string                      `json:"view"`
	Surface         string                      `json:"surface,omitempty"`
	RuntimeImageID  string                      `json:"runtime_image_id,omitempty"`
	CleanCompletion bool                        `json:"clean_completion"`
	ExitCode        int                         `json:"exit_code"`
	Stop            *pythonruntime.TerminalStop `json:"stop,omitempty"`
	StartedAt       time.Time                   `json:"started_at"`
	CompletedAt     time.Time                   `json:"completed_at"`
	Counts          ReceiptDocumentCounts       `json:"counts"`
}

type pythonReadRow struct {
	Type           string                        `json:"type"`
	ExecutionID    string                        `json:"execution_id"`
	Target         pythonruntime.CanonicalTarget `json:"target"`
	Revision       string                        `json:"revision"`
	BytesDelivered int64                         `json:"bytes_delivered"`
	UnsavedDraft   bool                          `json:"unsaved_draft,omitempty"`
}

type pythonChangeRow struct {
	Type              string                         `json:"type"`
	ExecutionID       string                         `json:"execution_id"`
	OperationID       string                         `json:"operation_id"`
	Operation         string                         `json:"operation"`
	Target            pythonruntime.CanonicalTarget  `json:"target"`
	PreviousTarget    *pythonruntime.CanonicalTarget `json:"previous_target,omitempty"`
	IsDir             bool                           `json:"is_dir,omitempty"`
	BaseRevision      string                         `json:"base_revision,omitempty"`
	CommittedRevision string                         `json:"committed_revision"`
	BytesWritten      int64                          `json:"bytes_written,omitempty"`
}

type pythonConflictRow struct {
	Type             string                        `json:"type"`
	ExecutionID      string                        `json:"execution_id"`
	OperationID      string                        `json:"operation_id"`
	Operation        string                        `json:"operation"`
	Target           pythonruntime.CanonicalTarget `json:"target"`
	ExpectedRevision string                        `json:"expected_revision"`
	ActualRevision   string                        `json:"actual_revision"`
	StopCode         pythonruntime.StopCode        `json:"stop_code"`
}

type pythonFailedAttemptRow struct {
	Type           string                         `json:"type"`
	ExecutionID    string                         `json:"execution_id"`
	OperationID    string                         `json:"operation_id"`
	Operation      string                         `json:"operation"`
	Target         pythonruntime.CanonicalTarget  `json:"target"`
	PreviousTarget *pythonruntime.CanonicalTarget `json:"previous_target,omitempty"`
	IsDir          bool                           `json:"is_dir,omitempty"`
	PartialFailure bool                           `json:"partial_failure,omitempty"`
}

type pythonRefusalRow struct {
	Type        string                        `json:"type"`
	ExecutionID string                        `json:"execution_id"`
	OperationID string                        `json:"operation_id"`
	Family      pythonruntime.EffectFamily    `json:"family"`
	Operation   string                        `json:"operation"`
	Target      pythonruntime.CanonicalTarget `json:"target"`
	Decision    pythonruntime.DecisionKind    `json:"decision"`
	StopCode    pythonruntime.StopCode        `json:"stop_code,omitempty"`
	Reason      string                        `json:"reason,omitempty"`
}

type pythonNetworkRow struct {
	Type           string `json:"type"`
	ExecutionID    string `json:"execution_id"`
	OperationID    string `json:"operation_id"`
	Method         string `json:"method"`
	Origin         string `json:"origin,omitempty"`
	Status         int    `json:"status,omitempty"`
	PartialFailure bool   `json:"partial_failure,omitempty"`
}

// ReceiptDocumentLines renders receipt as JSON Lines: row 0 is the program
// summary, followed by one row per read, change, conflict, failed attempt,
// refusal, and network request.
func ReceiptDocumentLines(receipt PythonReceipt) ([]string, error) {
	total := 1 + len(receipt.Reads) + len(receipt.Changes) + len(receipt.Conflicts) +
		len(receipt.FailedAttempts) + len(receipt.Refusals) + len(receipt.Network)
	lines := make([]string, 0, total)

	line, err := encodeReceiptLine(pythonProgramRow{
		Type:            "program",
		Kind:            "python",
		ExecutionID:     receipt.ExecutionID,
		CallID:          receipt.CallID,
		SessionID:       receipt.SessionID,
		Actor:           receipt.Actor,
		View:            receipt.View,
		Surface:         receipt.Surface,
		RuntimeImageID:  receipt.RuntimeImageID,
		CleanCompletion: receipt.CleanCompletion,
		ExitCode:        receipt.ExitCode,
		Stop:            receipt.Stop,
		StartedAt:       receipt.StartedAt,
		CompletedAt:     receipt.CompletedAt,
		Counts: ReceiptDocumentCounts{
			Reads:                 len(receipt.Reads),
			ReadsOmitted:          receipt.ReadsOmitted,
			Changes:               len(receipt.Changes),
			ChangesOmitted:        receipt.ChangesOmitted,
			Conflicts:             len(receipt.Conflicts),
			ConflictsOmitted:      receipt.ConflictsOmitted,
			FailedAttempts:        len(receipt.FailedAttempts),
			FailedAttemptsOmitted: receipt.FailedAttemptsOmitted,
			Refusals:              len(receipt.Refusals),
			RefusalsOmitted:       receipt.RefusalsOmitted,
			Network:               len(receipt.Network),
			NetworkOmitted:        receipt.NetworkOmitted,
		},
	})
	if err != nil {
		return nil, err
	}
	lines = append(lines, line)

	for _, r := range receipt.Reads {
		line, err := encodeReceiptLine(pythonReadRow{
			Type:           "read",
			ExecutionID:    receipt.ExecutionID,
			Target:         r.Target,
			Revision:       r.Revision,
			BytesDelivered: r.BytesDelivered,
			UnsavedDraft:   r.UnsavedDraft,
		})
		if err != nil {
			return nil, err
		}
		lines = append(lines, line)
	}
	for _, c := range receipt.Changes {
		line, err := encodeReceiptLine(pythonChangeRow{
			Type:              "change",
			ExecutionID:       receipt.ExecutionID,
			OperationID:       c.OperationID,
			Operation:         c.Operation,
			Target:            c.Target,
			PreviousTarget:    c.PreviousTarget,
			IsDir:             c.IsDir,
			BaseRevision:      c.BaseRevision,
			CommittedRevision: c.CommittedRevision,
			BytesWritten:      c.BytesWritten,
		})
		if err != nil {
			return nil, err
		}
		lines = append(lines, line)
	}
	for _, c := range receipt.Conflicts {
		line, err := encodeReceiptLine(pythonConflictRow{
			Type:             "conflict",
			ExecutionID:      receipt.ExecutionID,
			OperationID:      c.OperationID,
			Operation:        c.Operation,
			Target:           c.Target,
			ExpectedRevision: c.ExpectedRevision,
			ActualRevision:   c.ActualRevision,
			StopCode:         c.StopCode,
		})
		if err != nil {
			return nil, err
		}
		lines = append(lines, line)
	}
	for _, f := range receipt.FailedAttempts {
		line, err := encodeReceiptLine(pythonFailedAttemptRow{
			Type:           "failed_attempt",
			ExecutionID:    receipt.ExecutionID,
			OperationID:    f.OperationID,
			Operation:      f.Operation,
			Target:         f.Target,
			PreviousTarget: f.PreviousTarget,
			IsDir:          f.IsDir,
			PartialFailure: f.PartialFailure,
		})
		if err != nil {
			return nil, err
		}
		lines = append(lines, line)
	}
	for _, ref := range receipt.Refusals {
		line, err := encodeReceiptLine(pythonRefusalRow{
			Type:        "refusal",
			ExecutionID: receipt.ExecutionID,
			OperationID: ref.OperationID,
			Family:      ref.Family,
			Operation:   ref.Operation,
			Target:      ref.Target,
			Decision:    ref.Decision,
			StopCode:    ref.StopCode,
			Reason:      ref.Reason,
		})
		if err != nil {
			return nil, err
		}
		lines = append(lines, line)
	}
	for _, netReq := range receipt.Network {
		line, err := encodeReceiptLine(pythonNetworkRow{
			Type:           "network",
			ExecutionID:    receipt.ExecutionID,
			OperationID:    netReq.OperationID,
			Method:         netReq.Method,
			Origin:         netReq.Origin,
			Status:         netReq.Status,
			PartialFailure: netReq.PartialFailure,
		})
		if err != nil {
			return nil, err
		}
		lines = append(lines, line)
	}
	return lines, nil
}

// RenderReceiptDocumentPage returns rows [offset, offset+limit) for receipt.
// Callers must check offset <= total before calling (or handle offsetOutOfRange).
func RenderReceiptDocumentPage(receipt PythonReceipt, revision string, offset, limit int) (api.CommandReceiptDocumentPage, bool, error) {
	lines, err := ReceiptDocumentLines(receipt)
	if err != nil {
		return api.CommandReceiptDocumentPage{}, false, err
	}
	total := len(lines)
	if offset > total {
		return api.CommandReceiptDocumentPage{}, true, nil
	}
	end := min(total, offset+limit)
	rows := make([]api.CommandReceiptRow, 0, end-offset)
	for i := offset; i < end; i++ {
		rows = append(rows, api.CommandReceiptRow{Index: i, Text: lines[i]})
	}
	return api.CommandReceiptDocumentPage{
		Revision:  revision,
		TotalRows: total,
		Settled:   true,
		Offset:    offset,
		EndOffset: end,
		Complete:  end == total,
		Rows:      rows,
	}, false, nil
}

// SearchReceiptDocument finds query in the JSON Lines document of receipt,
// reusing the same match and cursor semantics as command receipt search.
func SearchReceiptDocument(
	ctx context.Context,
	sessionID string,
	receipt PythonReceipt,
	revision string,
	query, cursor string,
	caseSensitive bool,
	limit int,
) (api.CommandReceiptSearchPage, error) {
	out := api.CommandReceiptSearchPage{Matches: []api.CommandReceiptMatch{}}
	cursorScope := pagecursor.Scope(sessionID, receipt.ExecutionID, revision, query, strconv.FormatBool(caseSensitive))
	var at pythonReceiptSearchPos
	if cursor != "" {
		var err error
		if at, err = pythonReceiptSearchPages.Decode(cursor, cursorScope); err != nil {
			return out, err
		}
	}
	lines, err := ReceiptDocumentLines(receipt)
	if err != nil {
		return out, err
	}
	total := len(lines)
	if at.Row < 0 || at.Row > total || at.Column < 0 {
		return out, pagecursor.ErrInvalid
	}
	pattern := runematch.Compile(query, caseSensitive)
	stop := min(total, at.Row+pythonReceiptSearchRows)
	full := false
	for rowIdx := at.Row; rowIdx < stop && !full; rowIdx++ {
		column := 0
		if rowIdx == at.Row {
			column = at.Column
		}
		text := []rune(lines[rowIdx])
		next, err := pattern.Scan(ctx, text, column, func(start int) bool {
			out.Matches = append(out.Matches, api.CommandReceiptMatch{
				Row:    rowIdx,
				Column: start,
				Length: pattern.Len(),
			})
			return len(out.Matches) < limit
		})
		if err != nil {
			return out, err
		}
		at = pythonReceiptSearchPos{Row: rowIdx + 1}
		if len(out.Matches) == limit {
			if next < len(text) {
				at = pythonReceiptSearchPos{Row: rowIdx, Column: next}
			}
			full = true
			break
		}
	}
	if !full {
		at = pythonReceiptSearchPos{Row: stop}
	}
	if at.Row < total {
		if out.NextCursor, err = pythonReceiptSearchPages.Encode(cursorScope, at); err != nil {
			return out, err
		}
	}
	return out, nil
}

func encodeReceiptLine(record any) (string, error) {
	var out bytes.Buffer
	encoder := json.NewEncoder(&out)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(record); err != nil {
		return "", err
	}
	return strings.TrimSuffix(out.String(), "\n"), nil
}
