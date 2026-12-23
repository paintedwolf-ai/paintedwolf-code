package navcapture

import (
	"context"
	"errors"
)

// PartialReason says why a selection does not cover every file it could.
type PartialReason string

const (
	ReasonIndexing            PartialReason = "indexing"
	ReasonManifestIncomplete  PartialReason = "manifest_incomplete"
	ReasonManifestChanged     PartialReason = "manifest_changed"
	ReasonBoundaryTruncated   PartialReason = "boundary_truncated"
	ReasonUnsupportedLanguage PartialReason = "unsupported_language"
	ReasonPathRule            PartialReason = "path_rule"
	ReasonSizeCap             PartialReason = "size_cap"
	ReasonMissingPin          PartialReason = "missing_pin"
	ReasonStalePin            PartialReason = "stale_pin"
	ReasonReadFailed          PartialReason = "read_failed"
	ReasonParseFailure        PartialReason = "parse_failure"
	ReasonUnreadScript        PartialReason = "unread_script"
	ReasonQuotaCap            PartialReason = "quota_cap"
	ReasonAdmissionLimit      PartialReason = "admission_limit"
	ReasonCaptureGap          PartialReason = "capture_gap"
	ReasonDeadlineExceeded    PartialReason = "deadline_exceeded"
	ReasonCanceled            PartialReason = "canceled"
)

// or keeps the first reason found.
func (r PartialReason) or(next PartialReason) PartialReason {
	if r != "" {
		return r
	}
	return next
}

func contextReason(ctx context.Context) PartialReason {
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return ReasonDeadlineExceeded
	}
	return ReasonCanceled
}

func captureErrorReason(err error) PartialReason {
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return ReasonDeadlineExceeded
	case errors.Is(err, context.Canceled):
		return ReasonCanceled
	case errors.Is(err, ErrParseFailed):
		return ReasonParseFailure
	case errors.Is(err, ErrStalePin):
		return ReasonStalePin
	case errors.Is(err, ErrSizeCapExceeded):
		return ReasonSizeCap
	case errors.Is(err, errReadQuota):
		return ReasonQuotaCap
	default:
		return ReasonReadFailed
	}
}
