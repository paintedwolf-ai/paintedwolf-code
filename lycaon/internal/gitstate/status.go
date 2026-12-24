package gitstate

import (
	"bytes"
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"
)

// Change is one record of git status. From is the rename or copy source.
type Change struct {
	Code string
	Path string
	From string
}

// Status is one read of git status in porcelain v1 with NUL-separated records.
type Status struct {
	Branch  string
	Changes []Change
	// Unnamed holds the changes with a file name that is not UTF-8. Their paths
	// are Git's own bytes, which no request can address.
	Unnamed []Change
}

// Codes lists the two-letter code of every change, unnamed ones included.
func (s Status) Codes() []string {
	codes := make([]string, 0, len(s.Changes)+len(s.Unnamed))
	for _, changes := range [][]Change{s.Changes, s.Unnamed} {
		for _, change := range changes {
			codes = append(codes, change.Code)
		}
	}
	return codes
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
		r.keep(change)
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
	r.keep(change)
	return nil
}

func (r *StatusReader) keep(change Change) {
	if utf8.ValidString(change.Path) && utf8.ValidString(change.From) {
		r.status.Changes = append(r.status.Changes, change)
	} else {
		r.status.Unnamed = append(r.status.Unnamed, change)
	}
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

// ErrUnnamedPath reports a file name that is not UTF-8. A list of changes counts
// such a file; a request that has to address it is refused.
var ErrUnnamedPath = errors.New("a changed file has a name that is not UTF-8")

// ParsePath reads one path that Git wrote without quoting.
func ParsePath(raw []byte) (string, error) {
	if len(raw) == 0 {
		return "", fmt.Errorf("parse git path: %w", errEmptyPath)
	}
	if !utf8.Valid(raw) {
		return "", ErrUnnamedPath
	}
	return string(raw), nil
}
