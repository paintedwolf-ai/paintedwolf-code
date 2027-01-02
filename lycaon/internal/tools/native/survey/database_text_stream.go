package survey

import (
	"bytes"
	"context"
	"errors"
	"io"
	"io/fs"
	"path/filepath"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/sourcecatalog"
	"github.com/lycaon/lycaon/internal/sourcegraph/graph"
	"github.com/lycaon/lycaon/internal/sourcegraph/relation"
	"github.com/lycaon/lycaon/internal/textfile"
	"github.com/lycaon/lycaon/internal/tools"
)

var _ graph.TextView = (*DatabaseView)(nil)

// ListTextPaths lists readable text file paths in deterministic sorted order
// without reading file contents.
func (v *DatabaseView) ListTextPaths(ctx context.Context) ([]string, bool, error) {
	if err := v.Validate(ctx); err != nil {
		return nil, false, err
	}
	v.ensureScope()
	if v.draftsAtPin == nil {
		drafts, err := v.drafts(ctx)
		if err != nil {
			return nil, false, err
		}
		v.draftsAtPin = drafts
	}
	sel := scanSelection{}
	seen := make(map[string]struct{})
	var paths []string
	partial := false
	limit := v.fileCap()
	err := v.walkSources(ctx, func(e sourcecatalog.Entry) sourcecatalog.WalkStep {
		if ctx.Err() != nil {
			return sourcecatalog.WalkStop
		}
		step := v.admitEntry(sel, e)
		if step != sourcecatalog.WalkContinue || e.IsDir {
			return step
		}
		if err := v.admitText(e.Path); err != nil {
			partial = true
			return sourcecatalog.WalkContinue
		}
		if len(paths) >= limit {
			partial = true
			return sourcecatalog.WalkStop
		}
		seen[e.Path] = struct{}{}
		paths = append(paths, e.Path)
		return sourcecatalog.WalkContinue
	})
	if err != nil {
		return nil, false, err
	}
	for name := range v.selectDrafts(sel) {
		if _, exists := seen[name]; exists {
			continue
		}
		if err := v.admitText(name); err != nil {
			partial = true
			continue
		}
		if len(paths) >= limit {
			partial = true
			break
		}
		seen[name] = struct{}{}
		paths = append(paths, name)
	}
	slices.Sort(paths)
	return paths, partial, nil
}

// OpenText opens one readable text file through the host's unified file reader.
func (v *DatabaseView) OpenText(ctx context.Context, relPath string, explicit bool) (relation.TextFile, bool, bool, error) {
	if err := v.Validate(ctx); err != nil {
		return relation.TextFile{}, false, false, err
	}
	if relPath == "" || relPath == "." || !fs.ValidPath(relPath) || strings.Contains(relPath, "\\") {
		return relation.TextFile{}, false, false, nil
	}
	abs := filepath.Join(v.Root.Path, filepath.FromSlash(relPath))
	if v.OpenTextFile != nil {
		tf, ok, omitted, err := v.OpenTextFile(ctx, abs, relPath, explicit)
		if err != nil || !ok {
			return relation.TextFile{}, false, omitted, err
		}
		tf.Path = relPath
		if tf.FileVersion == "" && tf.Pin.SHA256 != "" {
			tf.FileVersion = tf.Pin.SHA256
		}
		return tf, true, omitted, nil
	}
	// Fallback for unit tests that construct DatabaseView without toolhost.
	if err := v.admitText(relPath); err != nil {
		return relation.TextFile{}, false, true, nil
	}
	if v.draftsAtPin == nil {
		drafts, err := v.drafts(ctx)
		if err != nil {
			return relation.TextFile{}, false, false, err
		}
		v.draftsAtPin = drafts
	}
	draft := v.draftsAtPin[relPath]
	if draft.ID == "" && v.Capture == nil {
		return relation.TextFile{}, false, false, nil
	}
	item, err := v.capture(ctx, relPath, draft)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) || errors.Is(err, graph.ErrRevoked) {
			return relation.TextFile{}, false, false, nil
		}
		return relation.TextFile{}, false, false, err
	}
	if item.oversized || strings.IndexByte(item.text, 0) >= 0 {
		item.drop()
		return relation.TextFile{}, false, false, nil
	}
	text := item.text
	version := item.file.Digest
	if version == "" {
		version = textfile.StringSHA256(text)
	}
	item.drop()
	return relation.TextFile{
		Path:        relPath,
		FileVersion: version,
		Reader:      io.NopCloser(bytes.NewReader([]byte(text))),
	}, true, false, nil
}

var _ tools.EditorDocumentState
