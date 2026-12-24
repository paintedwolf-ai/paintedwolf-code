package gitstate

import (
	"bytes"
	"errors"
	"fmt"
	"strings"
)

// Change is one record of git status. From is the rename or copy source. Paths
// are Git's own bytes, which need not be UTF-8.
type Change struct {
	Code string
	Path string
	From string
}

// Status is one read of git status in porcelain v1 with NUL-separated records.
type Status struct {
	Branch  string
	Changes []Change
}

// StatusReader builds a Status from records as Git writes them.
type StatusReader struct {
	status Status
	// pending is a rename or copy whose source is the next record.
	pending *Change
}

// Record reads one record without its NUL.
func (r *StatusReader) Record(record []byte) error {
	if r.pending != nil {
		if len(record) == 0 {
			return fmt.Errorf("parse git status: %w", errEmptyPath)
		}
		change := *r.pending
		change.From, r.pending = string(record), nil
		r.status.Changes = append(r.status.Changes, change)
		return nil
	}
	if len(record) == 0 {
		return nil
	}
	if branch, ok := bytes.CutPrefix(record, []byte("## ")); ok {
		r.status.Branch = string(branch)
		return nil
	}
	if len(record) < 4 || record[2] != ' ' {
		return fmt.Errorf("parse git status: malformed porcelain record")
	}
	change := Change{Code: string(record[:2]), Path: string(record[3:])}
	if strings.ContainsAny(change.Code, "RC") {
		r.pending = &change
		return nil
	}
	r.status.Changes = append(r.status.Changes, change)
	return nil
}

// Finish returns the status once Git has written its last record.
func (r *StatusReader) Finish() (Status, error) {
	if r.pending != nil {
		return Status{}, fmt.Errorf("parse git status: rename source missing")
	}
	return r.status, nil
}

// ParseStatus reads the complete output of git status.
func ParseStatus(raw []byte) (Status, error) {
	var reader StatusReader
	for record := range bytes.SplitSeq(raw, []byte{0}) {
		if err := reader.Record(record); err != nil {
			return Status{}, err
		}
	}
	return reader.Finish()
}

var errEmptyPath = errors.New("empty path")

// ParsePath reads one path that Git wrote without quoting. It keeps Git's own
// bytes: a name that is not UTF-8 works in a Git command and on disk.
func ParsePath(raw []byte) (string, error) {
	if len(raw) == 0 {
		return "", fmt.Errorf("parse git path: %w", errEmptyPath)
	}
	return string(raw), nil
}
