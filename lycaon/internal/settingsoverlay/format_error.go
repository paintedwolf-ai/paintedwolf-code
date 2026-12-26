package settingsoverlay

import (
	"errors"
	"fmt"

	wire "github.com/lycaon/lycaon/pkg/api"
)

var (
	ErrFormatTooNew     = errors.New("overlay_format newer than binary")
	ErrFormatInvalid    = errors.New("overlay_format invalid")
	ErrFormatUnreadable = errors.New("overlay format file unreadable")
)

// FormatFault says what keeps the overlay format from being used.
type FormatFault string

const (
	FormatFaultUnreadable        FormatFault = "unreadable"
	FormatFaultBrokenLink        FormatFault = "broken_link"
	FormatFaultFileMissing       FormatFault = "file_missing"
	FormatFaultNotYAML           FormatFault = "not_yaml"
	FormatFaultSeveralDocuments  FormatFault = "several_documents"
	FormatFaultMissing           FormatFault = "missing"
	FormatFaultNotWholeNumber    FormatFault = "not_whole_number"
	FormatFaultNotPositive       FormatFault = "not_positive"
	FormatFaultTooOldForArtifact FormatFault = "too_old_for_artifact"
	FormatFaultTooNew            FormatFault = "too_new"
)

// FormatFaults lists every fault a format file can have.
func FormatFaults() []FormatFault {
	return []FormatFault{
		FormatFaultUnreadable, FormatFaultBrokenLink, FormatFaultFileMissing, FormatFaultNotYAML, FormatFaultSeveralDocuments, FormatFaultMissing,
		FormatFaultNotWholeNumber, FormatFaultNotPositive, FormatFaultTooOldForArtifact, FormatFaultTooNew,
	}
}

// FormatError names the file that stops a project's settings from loading, what
// is wrong in it and which formats it may declare.
type FormatError struct {
	Path    string
	Target  string
	Fault   FormatFault
	Found   int
	Minimum int
	// Artifact is the overlay file that needs at least Minimum.
	Artifact string
	// File is the format file's place in its project, once a caller that knows
	// the project has stated it.
	File  *wire.NavigationTarget
	Cause error
}

func (e *FormatError) kind() error {
	switch e.Fault {
	case FormatFaultUnreadable:
		return ErrFormatUnreadable
	case FormatFaultTooNew:
		return ErrFormatTooNew
	default:
		return ErrFormatInvalid
	}
}

func (e *FormatError) Error() string {
	text := fmt.Sprintf("%v: %s: %s", e.kind(), e.Path, e.Fault)
	if e.Target != "" {
		text += " -> " + e.Target
	}
	if e.Cause != nil {
		text += ": " + e.Cause.Error()
	}
	return text
}

func (e *FormatError) Unwrap() []error {
	if e.Cause == nil {
		return []error{e.kind()}
	}
	return []error{e.kind(), e.Cause}
}

func (e *FormatError) NoticeCode() wire.NoticeCode {
	switch e.Fault {
	case FormatFaultUnreadable:
		return wire.NoticeCodeOverlayFormatUnreadable
	case FormatFaultTooNew:
		return wire.NoticeCodeOverlayFormatUnsupported
	default:
		return wire.NoticeCodeOverlayFormatInvalid
	}
}

// NoticeContext states the facts the notice for this error is written from.
func (e *FormatError) NoticeContext() map[string]any {
	out := map[string]any{
		"path": e.Path, "fault": string(e.Fault), "found": e.Found, "maximum": MaxFormat,
	}
	if e.Minimum > 0 {
		out["minimum"] = e.Minimum
	}
	if e.Artifact != "" {
		out["artifact"] = e.Artifact
	}
	if e.Target != "" {
		out["target"] = e.Target
	}
	if e.File != nil {
		out["open_target"] = e.File
	}
	if e.Cause != nil {
		out["reason"] = e.Cause.Error()
	}
	return out
}
