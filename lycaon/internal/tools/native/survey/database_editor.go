package survey

import (
	"context"
	"io/fs"
	"path/filepath"
	"strings"

	"github.com/lycaon/lycaon/internal/filekind"
	"github.com/lycaon/lycaon/internal/sourcegraph/graph"
	"github.com/lycaon/lycaon/internal/textfile"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native/sourceview"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
)

type databaseCapture struct {
	file      graph.File
	text      string
	header    []byte
	oversized bool
	close     func()
}

// Route every draft through the same attached-root and branch checks as an
// explicit read. Capture metadata before opening text so enumeration never
// holds an editor lock across a second document operation.
func (v *DatabaseView) drafts(ctx context.Context) (map[string]tools.EditorDocumentState, bool, error) {
	blocked := false
	drafts := map[string]tools.EditorDocumentState{}
	docs, ok := tools.ProjectDocuments(v.Tools)
	if !ok {
		return drafts, false, nil
	}
	branch, err := v.Tools.SourceBranch(v.Root.ID)
	if err != nil {
		return nil, false, err
	}
	err = docs.VisitUnsavedDocuments(ctx, v.Tools.Identity.ProjectID, branch, v.Root.ID, "", true, func(state tools.EditorDocumentState) error {
		if state.RootID != v.Root.ID || state.ID == "" || !fs.ValidPath(state.Path) || strings.Contains(state.Path, "\\") {
			return graph.ErrRevoked
		}
		if state.Path == "go.work" || strings.HasPrefix(state.Path, "vendor/") {
			blocked = true
		}
		if !v.acceptsSource(state.Path) && !(state.Path == "go.mod" && v.admitsPath(state.Path)) {
			return nil
		}
		if _, seen := drafts[state.Path]; seen {
			return graph.ErrRevoked
		}
		if len(drafts) >= graph.MaxFiles {
			return graph.ErrLimit
		}
		drafts[state.Path] = state
		return ctx.Err()
	})
	return drafts, blocked, err
}

func (v *DatabaseView) admitsPath(name string) bool {
	if !fs.ValidPath(name) || name == "." || strings.HasPrefix(name, ".") || strings.Contains(name, "/.") || strings.Contains(name, "\\") {
		return false
	}
	for i, r := range name {
		if r == '/' && v.Scope.Filter != nil && !v.Scope.Filter(name[:i], true) {
			return false
		}
	}
	if v.Scope.Filter != nil && !v.Scope.Filter(name, false) || !v.ignored.AdmitPath(name, false) {
		return false
	}
	return true
}
func (v *DatabaseView) acceptsSource(name string) bool {
	return v.admitsPath(name) && databaseLanguage(name)
}

func databaseLanguage(name string) bool {
	return filekind.LanguageForPath(name) != "" && filekind.GrammarForPath(name) != nil
}

func (v *DatabaseView) capture(ctx context.Context, name string, draft tools.EditorDocumentState) (databaseCapture, error) {
	abs := filepath.Join(v.Root.Path, filepath.FromSlash(name))
	source := databaseCapture{file: graph.File{Path: name, Lang: filekind.LanguageForPath(name)}}
	if draft.ID == "" {
		if v.Capture == nil {
			return databaseCapture{}, graph.ErrRevoked
		}
		captured, err := v.Capture(ctx, abs)
		if err != nil {
			return databaseCapture{}, err
		}
		source.close = captured.Close
		if source.close == nil {
			source.close = func() {}
		}
		if captured.Oversized {
			source.oversized = true
			source.header = captured.Header
			source.file = graph.File{
				Path:   name,
				Lang:   filekind.LanguageForPath(name),
				Digest: captured.Digest,
				Size:   captured.Size,
			}
			return source, nil
		}
		source.file = databaseFile(name, captured.Text)
		source.text = captured.Text
	} else {
		if draft.DraftBytes < 0 || v.Memory == nil {
			return databaseCapture{}, graph.ErrLimit
		}
		resolved, err := projectpaths.ResolveRead(ctx, v.Boundary, v.Tools, abs)
		if err != nil || resolved.Root.ID != v.Root.ID || resolved.ScopeRel != name || resolved.External {
			return databaseCapture{}, graph.ErrRevoked
		}
		if draft.DraftBytes > graph.MaxFileBytes {
			return v.captureOversizedDraft(ctx, name, draft, resolved)
		}
		release, err := v.Memory.ReserveProgramState(ctx, draft.DraftBytes)
		if err != nil {
			return databaseCapture{}, err
		}
		doc, open, err := sourceview.OpenPinnedDocument(ctx, v.Tools, resolved)
		if err != nil || !open || doc.ID != draft.ID || doc.Revision != draft.Revision || doc.Path != name || doc.RootID != v.Root.ID || int64(len(doc.Text)) > draft.DraftBytes {
			release()
			return databaseCapture{}, graph.ErrRevoked
		}
		source.text = doc.Text
		source.close = release
		// Editor SHA256 covers save encoding and line endings. Parsing uses the
		// original in-memory document, so its digest covers those UTF-8 bytes.
		source.file = databaseFile(name, doc.Text)
	}
	source.file.Size = int64(len(source.text))
	if source.file.Size > graph.MaxFileBytes {
		source.header = []byte(source.text[:min(len(source.text), graph.MaxHeaderBytes)])
		source.text = ""
		source.oversized = true
	}
	return source, nil
}

func (v *DatabaseView) captureOversizedDraft(ctx context.Context, name string, draft tools.EditorDocumentState, resolved projectpaths.Resolved) (databaseCapture, error) {
	doc, open, err := sourceview.OpenPinnedDocument(ctx, v.Tools, resolved)
	if err != nil || !open || doc.ID != draft.ID || doc.Revision != draft.Revision || doc.Path != name || doc.RootID != v.Root.ID || int64(len(doc.Text)) > draft.DraftBytes {
		return databaseCapture{}, graph.ErrRevoked
	}
	if int64(len(doc.Text)) <= graph.MaxFileBytes {
		release, err := v.Memory.ReserveProgramState(ctx, int64(len(doc.Text)))
		if err != nil {
			return databaseCapture{}, err
		}
		return databaseCapture{file: databaseFile(name, doc.Text), text: doc.Text, close: release}, nil
	}
	headerLen := min(len(doc.Text), graph.MaxHeaderBytes)
	release, err := v.Memory.ReserveProgramState(ctx, int64(headerLen))
	if err != nil {
		return databaseCapture{}, err
	}
	return databaseCapture{
		file:      databaseFile(name, doc.Text),
		header:    []byte(doc.Text[:headerLen]),
		oversized: true,
		close:     release,
	}, nil
}

func databaseFile(name, text string) graph.File {
	return graph.File{Path: name, Lang: filekind.LanguageForPath(name), Digest: textfile.StringSHA256(text), Size: int64(len(text))}
}
