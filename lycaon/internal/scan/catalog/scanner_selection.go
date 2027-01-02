package catalog

import (
	"errors"
	"fmt"
)

// ErrInvalidScanEngineSelection reports an explicit scanner that is not selected for the project.
type ErrInvalidScanEngineSelection struct {
	ScannerID string
	Reason    string
}

// ErrNoScannerForCategories reports an empty structured registry selection.
var ErrNoScannerForCategories = errors.New("no scanner for categories")

// UnreadSelectionError says why it is not known which scanners a project
// selects, naming the file and its fault.
type UnreadSelectionError struct {
	Cause error
}

func (e *UnreadSelectionError) Error() string { return e.Cause.Error() }

func (e *UnreadSelectionError) Unwrap() error { return e.Cause }

func (e *ErrInvalidScanEngineSelection) Error() string {
	return fmt.Sprintf("scanner %q cannot satisfy request: %s", e.ScannerID, e.Reason)
}
