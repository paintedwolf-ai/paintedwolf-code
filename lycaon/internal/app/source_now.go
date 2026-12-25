package app

import (
	"context"
	"errors"
	"io/fs"
	"path/filepath"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/protectedpath"
	"github.com/lycaon/lycaon/internal/recall"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
)

// sourceNow reads files as a command of tctx would: a worker finds its own copy,
// and an open editor its text. It asks nobody and records no read.
func sourceNow(boundary *sandbox.Boundary, tctx tools.ToolContext) recall.SourceReader {
	return func(ctx context.Context, rootID, path string) (recall.SourceNow, error) {
		roots := tctx.Source.Roots
		at := slices.IndexFunc(roots, func(root projectroot.RootRef) bool { return root.ID == rootID })
		if at < 0 || isProtectedSourcePath(path) {
			return recall.SourceNow{Refused: true}, nil
		}
		ctx = tools.WithCommandReadObserver(ctx, func(context.Context, string, string) error { return nil })
		named := projectroot.Qualify(roots, tctx.Source.ActiveRootID, roots[at], filepath.Join(roots[at].Path, filepath.FromSlash(path)))
		resolved, err := projectpaths.ResolveRead(ctx, boundary, tctx, named)
		if err != nil {
			return recall.SourceNow{Missing: fileGone(err), Refused: !fileGone(err) && readRefused(err)}, ctx.Err()
		}
		if resolvesToSourceCredentialFile(path, resolved) {
			return recall.SourceNow{Refused: true}, nil
		}
		stream, err := (native.ExecutionRevisions{Boundary: boundary}).OpenWalkedStream(ctx, tctx, resolved, nil, 0)
		if err != nil {
			return recall.SourceNow{Missing: fileGone(err)}, ctx.Err()
		}
		return recall.SourceNow{SHA256: stream.Revision.ContentSHA256}, stream.Reader.Close()
	}
}

func fileGone(err error) bool {
	reject := toolrejection.AsToolReject(err)
	return errors.Is(err, fs.ErrNotExist) || reject != nil && (reject.Code == policycode.ReadPathNotFound || reject.Code == policycode.ReadIsDirectory)
}

func readRefused(err error) bool {
	var scope *sandbox.ScopeError
	return toolrejection.AsToolReject(err) != nil || errors.As(err, &scope)
}

func isProtectedSourcePath(path string) bool {
	slashed := filepath.ToSlash(path)
	return protectedpath.IsCredentialFile(slashed) || protectedpath.IsCredentialFile(strings.ToLower(slashed))
}

func resolvesToSourceCredentialFile(declared string, resolved projectpaths.Resolved) bool {
	if isProtectedSourcePath(declared) || isProtectedSourcePath(resolved.ScopeRel) || isProtectedSourcePath(resolved.DisplayPath) {
		return true
	}
	target, err := filepath.EvalSymlinks(resolved.Abs)
	if err != nil {
		return false
	}
	if root, err := filepath.EvalSymlinks(resolved.Root.Path); err == nil {
		if rel, err := filepath.Rel(root, target); err == nil && rel != "" && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			if isProtectedSourcePath(rel) {
				return true
			}
		}
	}
	return isProtectedSourcePath(target)
}
