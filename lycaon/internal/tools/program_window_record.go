package tools

import (
	"context"
	"strings"
	"sync"

	"github.com/lycaon/lycaon/internal/hostmarker"
	"github.com/lycaon/lycaon/internal/tools/native/toolkit"
)

// ProgramWindow is a source window a host operation returned in a program's output,
// from the operation's own result. Body holds the host's numbered rows.
type ProgramWindow struct {
	Path             string
	RootID           string
	ScopeRel         string
	DocumentID       string
	DocumentRevision int64
	StartLine        int
	EndLine          int
	Body             string
}

// ProgramWindows collects one program's windows until its output is delivered.
type ProgramWindows struct {
	mu   sync.Mutex
	rows []ProgramWindow
}

// Take returns the windows recorded so far and clears them.
func (w *ProgramWindows) Take() []ProgramWindow {
	if w == nil {
		return nil
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	rows := w.rows
	w.rows = nil
	return rows
}

type programWindowsKey struct{}

// WithProgramWindows binds a program's collector to its operations.
func WithProgramWindows(ctx context.Context, windows *ProgramWindows) context.Context {
	return context.WithValue(ctx, programWindowsKey{}, windows)
}

// RecordProgramWindow notes a window; outside a program it does nothing.
func RecordProgramWindow(ctx context.Context, window ProgramWindow) {
	windows, _ := ctx.Value(programWindowsKey{}).(*ProgramWindows)
	if windows == nil {
		return
	}
	windows.mu.Lock()
	defer windows.mu.Unlock()
	windows.rows = append(windows.rows, window)
}

// MatchesWholeDocumentWindow reports whether a 1-based numbered window covers
// the complete text of doc. A window read from the file has its carriage
// returns, which doc.Text leaves out.
func MatchesWholeDocumentWindow(ctx context.Context, documents EditorDocuments, projectID string, doc EditorDocumentText, startLine, endLine int, body string) bool {
	lines := toolkit.SplitLines(doc.Text)
	if startLine != 1 || body == "" || endLine != len(lines) {
		return false
	}
	if body == hostmarker.FormatNumberedLines(lines, 1) {
		return true
	}
	if !strings.Contains(body, "\r") {
		return false
	}
	file, err := documents.DraftFile(ctx, projectID, doc.ID, doc.Revision)
	return err == nil && body == hostmarker.FormatNumberedLines(toolkit.SplitLines(file.Content), 1)
}
