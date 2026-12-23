package fileedit

import "github.com/lycaon/lycaon/pkg/api"

// Log holds one result's text changes within its bounds, and tracks the files
// it had to leave out.
type Log struct {
	// FileEdits holds the text changes, one per file.
	FileEdits []api.FileEditSnapshot
	// FileEditsOmitted counts text changes past the bounds of FileEdits.
	FileEditsOmitted int
	omitted          Omitted
}

// RecordFileEdit records a landed text change.
func (l *Log) RecordFileEdit(edit api.FileEditSnapshot) {
	l.FileEdits, l.FileEditsOmitted = l.omitted.Record(l.FileEdits, l.FileEditsOmitted, edit)
}

// MergeFileEdits joins a child's changes by the rules of one result.
func (l *Log) MergeFileEdits(child *Log) {
	for _, edit := range child.FileEdits {
		l.RecordFileEdit(edit)
	}
	l.FileEdits, l.FileEditsOmitted = l.omitted.Merge(l.FileEdits, l.FileEditsOmitted, &child.omitted, child.FileEditsOmitted)
}

// TakeFileEdits drains the changes recorded so far, and keeps counting later
// edits of the files already left out.
func (l *Log) TakeFileEdits() Log {
	taken := Log{FileEdits: l.FileEdits, FileEditsOmitted: l.FileEditsOmitted, omitted: l.omitted.TakeCommitted()}
	l.FileEdits, l.FileEditsOmitted = nil, 0
	return taken
}

// OmittedFileEdits returns the files left out of FileEdits.
func (l *Log) OmittedFileEdits() Omitted { return l.omitted }
