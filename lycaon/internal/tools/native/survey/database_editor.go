package survey

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"

	"github.com/lycaon/lycaon/internal/filekind"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/git"
	"github.com/lycaon/lycaon/internal/howl/workspace"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/sourcegraph/graph"
	"github.com/lycaon/lycaon/internal/textfile"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native"
	"github.com/lycaon/lycaon/internal/tools/native/sourceview"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
)

type databaseCapture struct {
	file        graph.File
	text        string
	blobOID     git.BlobID
	observation fspath.FileObservation
	settled     bool
	stable      bool
	close       func()
}

func databaseIdentityBytes(f graph.File) int64 {
	return int64(len(f.Path)+len(f.Lang)+len(f.Digest)) + 128
}

// classifyViewError keeps reached limits and caller cancellation as their own
// reasons, maps genuine file/access changes to graph.ErrRevoked, and reports
// plain OS/storage read errors as workspace.ErrUnreadable without leaking paths.
func classifyViewError(ctx context.Context, err error) error {
	if err == nil {
		return nil
	}
	if ctx != nil && ctx.Err() != nil {
		return ctx.Err()
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	if errors.Is(err, graph.ErrLimit) {
		return err
	}
	var memLimit *toolcontract.ProgramMemoryLimitError
	if errors.As(err, &memLimit) {
		return errors.Join(graph.ErrLimit, err)
	}
	var scopeErr *sandbox.ScopeError
	if errors.Is(err, graph.ErrRevoked) ||
		errors.Is(err, fs.ErrNotExist) ||
		errors.Is(err, fs.ErrPermission) ||
		errors.Is(err, errDirectoryReplaced) ||
		errors.Is(err, git.ErrBlobTooLarge) ||
		errors.Is(err, sandbox.ErrPathEscape) ||
		errors.Is(err, sandbox.ErrToolNotAllowedByProfile) ||
		errors.As(err, &scopeErr) ||
		toolrejection.AsToolReject(err) != nil {
		return graph.ErrRevoked
	}
	return workspace.ErrUnreadable
}

// classifyAccessError keeps reached limits and caller cancellation as their own
// reasons; any profile or scope error reports graph.ErrRevoked.
func classifyAccessError(ctx context.Context, err error) error {
	if err == nil {
		return nil
	}
	if ctx != nil && ctx.Err() != nil {
		return ctx.Err()
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	if errors.Is(err, graph.ErrLimit) {
		return err
	}
	var memLimit *toolcontract.ProgramMemoryLimitError
	if errors.As(err, &memLimit) {
		return errors.Join(graph.ErrLimit, err)
	}
	return graph.ErrRevoked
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

// admitsEntry is the rule for which entries a reader may see. It assumes the
// parent directory was admitted, as in a walk that prunes refused directories.
func (v *DatabaseView) admitsEntry(name string, dir bool) bool {
	if !fs.ValidPath(name) || strings.HasPrefix(path.Base(name), ".") || strings.Contains(name, "\\") {
		return false
	}
	if v.Scope.Filter != nil && !v.Scope.Filter(name, dir) {
		return false
	}
	if dir {
		_, prune := v.ignored.PruneDir(name, "")
		return !prune
	}
	return v.ignored.AdmitFile(name, "")
}

// admitsPath applies admitsEntry to a file named outside a walk and to each of
// its parent directories.
func (v *DatabaseView) admitsPath(name string) bool {
	for i, r := range name {
		if r == '/' && !v.admitsEntry(name[:i], true) {
			return false
		}
	}
	return v.admitsEntry(name, false)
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
		var proof native.DiskReadProof
		readCtx := native.WithDiskReadObserver(ctx, func(p native.DiskReadProof) {
			proof = p
		})
		text, close, err := v.Capture(readCtx, abs)
		if err != nil {
			return databaseCapture{}, err
		}
		source.file = databaseFile(name, text)
		source.text = text
		source.observation = proof.Observation
		source.settled = proof.Settled
		source.stable = proof.Stable
		source.close = close
	} else {
		if draft.DraftBytes < 0 || draft.DraftBytes > graph.MaxFileBytes || v.Memory == nil {
			return databaseCapture{}, graph.ErrLimit
		}
		resolved, err := projectpaths.ResolveRead(ctx, v.Boundary, v.Tools, abs)
		if err != nil {
			return databaseCapture{}, classifyViewError(ctx, err)
		}
		if resolved.Root.ID != v.Root.ID || resolved.ScopeRel != name || resolved.External {
			return databaseCapture{}, graph.ErrRevoked
		}
		release, err := v.Memory.ReserveProgramState(ctx, draft.DraftBytes)
		if err != nil {
			return databaseCapture{}, classifyViewError(ctx, err)
		}
		doc, open, err := sourceview.OpenPinnedDocument(ctx, v.Tools, resolved)
		if err != nil {
			release()
			return databaseCapture{}, classifyViewError(ctx, err)
		}
		if !open || doc.ID != draft.ID || doc.Revision != draft.Revision || doc.Path != name || doc.RootID != v.Root.ID || int64(len(doc.Text)) > draft.DraftBytes {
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
		source.close()
		return databaseCapture{}, graph.ErrLimit
	}
	return source, nil
}

func databaseFile(name, text string) graph.File {
	return graph.File{Path: name, Lang: filekind.LanguageForPath(name), Digest: textfile.StringSHA256(text), Size: int64(len(text))}
}

func (v *DatabaseView) reuseCachedDigest(ctx context.Context, root *os.Root, name string) (databaseCapture, bool, error) {
	abs := filepath.Join(v.Root.Path, filepath.FromSlash(name))
	cached, ok := v.Digests.Get(v.Root.ID, abs)
	if !ok || !cached.Settled {
		return databaseCapture{}, false, nil
	}
	info, err := root.Lstat(name)
	if err != nil || !info.Mode().IsRegular() {
		return databaseCapture{}, false, nil
	}
	live := fspath.ObserveFile(info)
	if !live.Known || live != cached.Observation ||
		cached.Size > graph.MaxFileBytes ||
		cached.Lang != filekind.LanguageForPath(name) ||
		cached.Digest == "" {
		return databaseCapture{}, false, nil
	}
	file := graph.File{Path: name, Lang: cached.Lang, Digest: cached.Digest, Size: cached.Size}
	release := func() {}
	if v.Memory != nil {
		var memErr error
		release, memErr = v.Memory.ReserveProgramState(ctx, databaseIdentityBytes(file))
		if memErr != nil {
			return databaseCapture{}, false, classifyViewError(ctx, memErr)
		}
	}
	return databaseCapture{
		file:        file,
		observation: cached.Observation,
		settled:     true,
		stable:      true,
		close:       release,
	}, true, nil
}

func (v *DatabaseView) recordCachedDigest(ctx context.Context, name string, source databaseCapture) {
	abs := filepath.Join(v.Root.Path, filepath.FromSlash(name))
	if source.stable && source.observation.Known {
		v.Digests.Put(ctx, v.Root.ID, abs, workspace.FileDigest{
			Observation: source.observation,
			Settled:     source.settled,
			Digest:      source.file.Digest,
			Lang:        source.file.Lang,
			Size:        source.file.Size,
		})
		return
	}
	v.Digests.Delete(v.Root.ID, abs)
}
