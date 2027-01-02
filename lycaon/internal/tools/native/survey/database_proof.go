package survey

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"

	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/howl/workspace"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/sourcegraph/graph"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolrejection"
)

// Only a live observation of an admitted path can reuse the previous digest.
// Text still comes from a checked capture when a query needs it.
func (v *DatabaseView) pinContent(ctx context.Context, root *os.Root, name string) (*databaseCapture, error) {
	if _, draft := v.draftsAtPin[name]; draft || v.Digests == nil {
		return v.captureHeld(ctx, name)
	}
	path := filepath.FromSlash(name)
	abs := filepath.Join(v.Root.Path, path)
	cached, ok := v.Digests.Get(v.Root.ID, abs)
	if ok && cached.Settled && cached.Observation.Known && cached.Size <= graph.MaxFileBytes {
		info, err := root.Lstat(path)
		if err == nil && info.Mode().IsRegular() && fspath.ObserveFile(info) == cached.Observation {
			file := graph.File{Path: name, Lang: cached.Lang, Digest: cached.Digest, Size: cached.Size}
			return &databaseCapture{file: file, seen: cached.Observation}, nil
		}
	}
	item, err := v.captureHeld(ctx, name)
	if err != nil || !item.seen.Known || item.oversized {
		v.Digests.Delete(v.Root.ID, abs)
		return item, err
	}
	v.Digests.Put(ctx, v.Root.ID, abs, workspace.FileDigest{
		Observation: item.seen, Settled: true,
		Digest: item.file.Digest, Lang: item.file.Lang, Size: item.file.Size,
	})
	return item, nil
}

func pinnedReadError(ctx context.Context, err error) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	var limit *toolcontract.ProgramMemoryLimitError
	var scope *sandbox.ScopeError
	switch {
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded), errors.Is(err, graph.ErrLimit):
		return err
	case errors.As(err, &limit):
		return errors.Join(graph.ErrLimit, err)
	case errors.Is(err, fs.ErrNotExist), errors.Is(err, syscall.ENOTDIR), errors.Is(err, fs.ErrPermission),
		errors.Is(err, sandbox.ErrPathEscape), errors.Is(err, graph.ErrRevoked), errors.As(err, &scope), toolrejection.AsToolReject(err) != nil:
		return graph.ErrRevoked
	}
	return workspace.ErrUnreadable
}
