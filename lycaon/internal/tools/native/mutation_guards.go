package native

import (
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strings"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/toolrejection"

	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/textfile"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native/sourceview"
	"github.com/lycaon/lycaon/internal/tools/native/toolkit"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
	"github.com/lycaon/lycaon/internal/tools/readcaps"
)

const (
	hostChmodMaxPaths         = 20
	hostDeleteMaxPaths        = 20
	hostCopyMaxPairs          = 10
	hostMoveMaxPairs          = 10
	hostMkdirMaxPaths         = 20
	hostChownMaxPaths         = 20
	defaultCopyMaxBytes int64 = 10 << 20 // 10 MiB
)

// FilePair is one source and destination of a copy or move.
type FilePair struct {
	From string
	To   string
}

// guardMutationContent rejects proposed text the text gateway cannot retain:
// content above the mutation budget, or bytes that cannot reopen as text.
func guardMutationContent(tool, path, content string) error {
	_, err := textfile.EncodeBounded(content, textfile.UTF8, textfile.LimitsForRaw(readcaps.MaxMutationBytes))
	if err == nil {
		return nil
	}
	if errors.Is(err, textfile.ErrRawTooLarge) || errors.Is(err, textfile.ErrTextTooLarge) {
		return sourceview.MutationSizeReject(tool, path, int64(len(content)))
	}
	return &toolrejection.ToolReject{
		Code: policycode.WriteBinaryDenied,
		Data: map[string]any{
			"path":           path,
			"bytes":          len(content),
			"reason":         err.Error(),
			"max_file_bytes": readcaps.MaxMutationBytes,
			"tool":           tool,
		},
	}
}

func parseChmodPaths(args map[string]any) ([]string, error) {
	return parseBoundedPaths(args, hostChmodMaxPaths, func(max, got int) error {
		return &toolrejection.ToolReject{
			Code: policycode.ChmodBulkDenied,
			Data: map[string]any{"max_paths": max, "requested": got},
		}
	})
}

func parseChownPaths(args map[string]any) ([]string, error) {
	return parseBoundedPaths(args, hostChownMaxPaths, func(max, got int) error {
		return &toolrejection.ToolReject{
			Code: policycode.ChownBulkDenied,
			Data: map[string]any{"max_paths": max, "requested": got},
		}
	})
}

func parseDeletePaths(args map[string]any) ([]string, error) {
	return parseBoundedPaths(args, hostDeleteMaxPaths, func(max, got int) error {
		return &toolrejection.ToolReject{
			Code: policycode.DeleteBulkDenied,
			Data: map[string]any{"max_paths": max, "requested": got},
		}
	})
}

func parseCopyPairs(args map[string]any) ([]FilePair, int64, error) {
	maxBytes := defaultCopyMaxBytes
	if raw, present := args["max_file_bytes"]; present {
		maxBytes = 0
		switch value := raw.(type) {
		case float64:
			if value > 0 && value < float64(math.MaxInt64) && math.Trunc(value) == value {
				maxBytes = int64(value)
			}
		case int:
			maxBytes = int64(value)
		case int64:
			maxBytes = value
		}
		if maxBytes <= 0 {
			return nil, 0, toolrejection.RejectInvalidArguments(policycode.ToolArgsInvalid, map[string]any{"reason": "max_file_bytes must be a positive signed 64-bit integer"})
		}
	}

	pairs, err := parseFilePairs(args, "copies", hostCopyMaxPairs, policycode.CopyBulkDenied)
	return pairs, maxBytes, err
}

func parseMovePairs(args map[string]any) ([]FilePair, error) {
	return parseFilePairs(args, "moves", hostMoveMaxPairs, policycode.MoveBulkDenied)
}

func parseMkdirPaths(args map[string]any) ([]string, error) {
	return parseBoundedPaths(args, hostMkdirMaxPaths, func(max, got int) error {
		return &toolrejection.ToolReject{
			Code: policycode.MkdirBulkDenied,
			Data: map[string]any{"max_paths": max, "requested": got},
		}
	})
}

func parseFilePairs(args map[string]any, key string, maxItems int, bulkCode policycode.Code) ([]FilePair, error) {
	raw, ok := args[key].([]any)
	if !ok || len(raw) == 0 {
		return nil, toolkit.MissingArg(key)
	}
	if len(raw) > maxItems {
		return nil, &toolrejection.ToolReject{
			Code: bulkCode,
			Data: map[string]any{"max_pairs": maxItems, "requested": len(raw)},
		}
	}
	out := make([]FilePair, 0, len(raw))
	for _, item := range raw {
		pairMap, ok := item.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("invalid %q entry", key)
		}
		from, _ := pairMap["from"].(string)
		to, _ := pairMap["to"].(string)
		if strings.TrimSpace(from) == "" || strings.TrimSpace(to) == "" {
			return nil, fmt.Errorf("invalid %q entry: need from and to", key)
		}
		out = append(out, FilePair{
			From: strings.TrimSpace(from),
			To:   strings.TrimSpace(to),
		})
	}
	return out, nil
}

func parseBoundedPaths(args map[string]any, maxItems int, overLimit func(max, got int) error) ([]string, error) {
	raw, ok := args["paths"].([]any)
	if !ok || len(raw) == 0 {
		return nil, toolkit.MissingArg("paths")
	}
	if len(raw) > maxItems {
		return nil, overLimit(maxItems, len(raw))
	}
	out := make([]string, 0, len(raw))
	for _, item := range raw {
		s, ok := item.(string)
		if !ok || strings.TrimSpace(s) == "" {
			return nil, fmt.Errorf("invalid \"paths\" entry")
		}
		out = append(out, strings.TrimSpace(s))
	}
	return out, nil
}

func assertChmodTarget(
	ctx context.Context,
	boundary *sandbox.Boundary,
	tctx tools.ToolContext,
	relPath, profileID string,
) (target mutationTarget, resolved projectpaths.Resolved, modeBefore os.FileMode, err error) {
	resolved, err = assertChmodWritePath(ctx, boundary, tctx, relPath, profileID)
	if err != nil {
		return mutationTarget{}, projectpaths.Resolved{}, 0, err
	}
	info, err := os.Lstat(resolved.Abs)
	if err != nil {
		if os.IsNotExist(err) {
			return mutationTarget{}, projectpaths.Resolved{}, 0, &toolrejection.ToolReject{
				Code: policycode.ChmodNotFound,
				Data: map[string]any{"path": filepath.ToSlash(relPath)},
			}
		}
		return mutationTarget{}, projectpaths.Resolved{}, 0, fmt.Errorf("chmod %s: %w", relPath, err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		target, readErr := os.Readlink(resolved.Abs)
		if readErr != nil {
			return mutationTarget{}, projectpaths.Resolved{}, 0, fmt.Errorf("chmod %s: read symlink: %w", relPath, readErr)
		}
		resolvedRel := sourceview.SymlinkTarget(resolved.Root.Path, resolved.ScopeRel, target)
		if resolvedRel == "" {
			return mutationTarget{}, projectpaths.Resolved{}, 0, &toolrejection.ToolReject{
				Code: policycode.ChmodSymlinkEscape,
				Data: map[string]any{"path": filepath.ToSlash(relPath)},
			}
		}
		if err := boundary.AssertWriteScope(ctx, resolved.Root.Path, resolvedRel, profileID); err != nil {
			if reject := writeScopeReject(ctx, boundary, tctx, resolvedRel, profileID, "chmod", err); !errors.Is(reject, err) {
				return mutationTarget{}, projectpaths.Resolved{}, 0, reject
			}
			return mutationTarget{}, projectpaths.Resolved{}, 0, &toolrejection.ToolReject{
				Code: policycode.ChmodSymlinkEscape,
				Data: map[string]any{"path": filepath.ToSlash(relPath), "symlink_target": resolvedRel},
			}
		}
		// The descriptor walk refuses symlinks, so the mutation targets the
		// in-scope link destination the guard just approved.
		fullPath, resolveErr := boundary.ResolveAbs(resolved.Root.Path, resolvedRel)
		if resolveErr != nil {
			return mutationTarget{}, projectpaths.Resolved{}, 0, resolveErr
		}
		info, err = os.Lstat(fullPath)
		if err != nil {
			if os.IsNotExist(err) {
				return mutationTarget{}, projectpaths.Resolved{}, 0, &toolrejection.ToolReject{
					Code: policycode.ChmodNotFound,
					Data: map[string]any{"path": filepath.ToSlash(relPath)},
				}
			}
			return mutationTarget{}, projectpaths.Resolved{}, 0, fmt.Errorf("chmod %s: %w", relPath, err)
		}
		resolved.Abs, resolved.ScopeRel = fullPath, resolvedRel
	}
	return resolvedMutationTarget(resolved), resolved, info.Mode(), nil
}

func assertChownTarget(
	ctx context.Context,
	boundary *sandbox.Boundary,
	tctx tools.ToolContext,
	relPath, profileID string,
) (target mutationTarget, uidBefore, gidBefore int, err error) {
	resolved, err := assertChownWritePath(ctx, boundary, tctx, relPath, profileID)
	if err != nil {
		return mutationTarget{}, 0, 0, err
	}
	info, err := os.Lstat(resolved.Abs)
	if err != nil {
		if os.IsNotExist(err) {
			return mutationTarget{}, 0, 0, &toolrejection.ToolReject{
				Code: policycode.ChownNotFound,
				Data: map[string]any{"path": filepath.ToSlash(relPath)},
			}
		}
		return mutationTarget{}, 0, 0, fmt.Errorf("chown %s: %w", relPath, err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		target, readErr := os.Readlink(resolved.Abs)
		if readErr != nil {
			return mutationTarget{}, 0, 0, fmt.Errorf("chown %s: read symlink: %w", relPath, readErr)
		}
		resolvedRel := sourceview.SymlinkTarget(resolved.Root.Path, resolved.ScopeRel, target)
		if resolvedRel == "" {
			return mutationTarget{}, 0, 0, &toolrejection.ToolReject{
				Code: policycode.ChownSymlinkEscape,
				Data: map[string]any{"path": filepath.ToSlash(relPath)},
			}
		}
		if err := boundary.AssertWriteScope(ctx, resolved.Root.Path, resolvedRel, profileID); err != nil {
			if reject := writeScopeReject(ctx, boundary, tctx, resolvedRel, profileID, "chown", err); !errors.Is(reject, err) {
				return mutationTarget{}, 0, 0, reject
			}
			return mutationTarget{}, 0, 0, &toolrejection.ToolReject{
				Code: policycode.ChownSymlinkEscape,
				Data: map[string]any{"path": filepath.ToSlash(relPath), "symlink_target": resolvedRel},
			}
		}
		fullPath, resolveErr := boundary.ResolveAbs(resolved.Root.Path, resolvedRel)
		if resolveErr != nil {
			return mutationTarget{}, 0, 0, resolveErr
		}
		resolved.Abs, resolved.ScopeRel = fullPath, resolvedRel
	}
	uidBefore, gidBefore, err = fileOwnership(resolved.Abs)
	if err != nil {
		return mutationTarget{}, 0, 0, fmt.Errorf("chown %s: %w", relPath, err)
	}
	return resolvedMutationTarget(resolved), uidBefore, gidBefore, nil
}

func assertChownWritePath(
	ctx context.Context,
	boundary *sandbox.Boundary,
	tctx tools.ToolContext,
	relPath, profileID string,
) (projectpaths.Resolved, error) {
	return assertWritePath(ctx, boundary, tctx, relPath, profileID, "chown", func(path string) error {
		return &toolrejection.ToolReject{Code: policycode.ChownPathDenied, Data: map[string]any{"path": path}}
	})
}

func assertChmodWritePath(
	ctx context.Context,
	boundary *sandbox.Boundary,
	tctx tools.ToolContext,
	relPath, profileID string,
) (projectpaths.Resolved, error) {
	return assertWritePath(ctx, boundary, tctx, relPath, profileID, "chmod", func(path string) error {
		return &toolrejection.ToolReject{Code: policycode.ChmodPathDenied, Data: map[string]any{"path": path}}
	})
}

func assertDeleteWritePath(
	ctx context.Context,
	boundary *sandbox.Boundary,
	tctx tools.ToolContext,
	relPath, profileID string,
) (projectpaths.Resolved, error) {
	return assertWritePath(ctx, boundary, tctx, relPath, profileID, "delete", func(path string) error {
		return &toolrejection.ToolReject{Code: policycode.DeletePathDenied, Data: map[string]any{"path": path}}
	})
}

func assertCopySourcePath(
	ctx context.Context,
	boundary *sandbox.Boundary,
	tctx tools.ToolContext,
	relPath, profileID string,
) (projectpaths.Resolved, error) {
	if sandbox.HasParentTraversal(relPath) {
		return projectpaths.Resolved{}, &toolrejection.ToolReject{Code: policycode.CopyPathDenied, Data: map[string]any{"path": filepath.ToSlash(relPath)}}
	}
	// Session @output ($output/...) is read-only by design: allow copying from
	// it via ResolveRead (requiring both VirtualOutputLabel and ToolOutput) and
	// preserve any structured output read refusal without falling through to
	// write validation. All workspace and scratch sources stay under
	// assertCopyWritePath (preserving .git internals refusal in copy and copy_page).
	resolved, readErr := projectpaths.ResolveRead(ctx, boundary, tctx, relPath)
	if readErr != nil {
		if area, _, ok := projectroot.SessionAddress(relPath); ok && area == projectroot.VirtualOutputLabel {
			return projectpaths.Resolved{}, readErr
		}
		var reject *toolrejection.ToolReject
		if errors.As(readErr, &reject) && reject.Code == policycode.CommandOutputReadUnavailable {
			return projectpaths.Resolved{}, readErr
		}
	} else if resolved.Root.ID == projectroot.VirtualOutputLabel && resolved.ToolOutput {
		return resolved, nil
	}
	return assertCopyWritePath(ctx, boundary, tctx, relPath, profileID)
}

func assertCopyWritePath(
	ctx context.Context,
	boundary *sandbox.Boundary,
	tctx tools.ToolContext,
	relPath, profileID string,
) (projectpaths.Resolved, error) {
	return assertWritePath(ctx, boundary, tctx, relPath, profileID, "copy", func(path string) error {
		return &toolrejection.ToolReject{Code: policycode.CopyPathDenied, Data: map[string]any{"path": path}}
	})
}

func assertMoveWritePath(
	ctx context.Context,
	boundary *sandbox.Boundary,
	tctx tools.ToolContext,
	relPath, profileID string,
) (projectpaths.Resolved, error) {
	return assertWritePath(ctx, boundary, tctx, relPath, profileID, "move", func(path string) error {
		return &toolrejection.ToolReject{Code: policycode.MovePathDenied, Data: map[string]any{"path": path}}
	})
}

func assertMkdirWritePath(
	ctx context.Context,
	boundary *sandbox.Boundary,
	tctx tools.ToolContext,
	relPath, profileID string,
) (projectpaths.Resolved, error) {
	return assertWritePath(ctx, boundary, tctx, relPath, profileID, "mkdir", func(path string) error {
		return &toolrejection.ToolReject{Code: policycode.MkdirPathDenied, Data: map[string]any{"path": path}}
	})
}

func assertMutationFileSource(
	ctx context.Context,
	boundary *sandbox.Boundary,
	tctx tools.ToolContext,
	relPath, profileID, tool string,
	notFoundCode policycode.Code, isDirCode policycode.Code, symlinkEscapeCode policycode.Code,
	assertPath func(context.Context, *sandbox.Boundary, tools.ToolContext, string, string) (projectpaths.Resolved, error),
) (projectpaths.Resolved, error) {
	resolved, err := assertPath(ctx, boundary, tctx, relPath, profileID)
	if err != nil {
		return projectpaths.Resolved{}, err
	}
	info, err := os.Lstat(resolved.Abs)
	if err != nil {
		if os.IsNotExist(err) {
			return projectpaths.Resolved{}, &toolrejection.ToolReject{
				Code: notFoundCode,
				Data: map[string]any{"path": filepath.ToSlash(relPath)},
			}
		}
		return projectpaths.Resolved{}, fmt.Errorf("%s %s: %w", tool, relPath, err)
	}
	if info.IsDir() {
		return projectpaths.Resolved{}, &toolrejection.ToolReject{
			Code: isDirCode,
			Data: map[string]any{"path": filepath.ToSlash(relPath)},
		}
	}
	if info.Mode()&os.ModeSymlink != 0 {
		target, readErr := os.Readlink(resolved.Abs)
		if readErr != nil {
			return projectpaths.Resolved{}, fmt.Errorf("%s %s: read symlink: %w", tool, relPath, readErr)
		}
		resolvedRel := sourceview.SymlinkTarget(resolved.Root.Path, resolved.ScopeRel, target)
		if resolvedRel == "" {
			return projectpaths.Resolved{}, &toolrejection.ToolReject{
				Code: symlinkEscapeCode,
				Data: map[string]any{"path": filepath.ToSlash(relPath)},
			}
		}
		if err := boundary.AssertWriteScope(ctx, resolved.Root.Path, resolvedRel, profileID); err != nil {
			if reject := writeScopeReject(ctx, boundary, tctx, resolvedRel, profileID, tool, err); !errors.Is(reject, err) {
				return projectpaths.Resolved{}, reject
			}
			return projectpaths.Resolved{}, &toolrejection.ToolReject{
				Code: symlinkEscapeCode,
				Data: map[string]any{"path": filepath.ToSlash(relPath), "symlink_target": resolvedRel},
			}
		}
		fullPath, err := boundary.ResolveAbs(resolved.Root.Path, resolvedRel)
		if err != nil {
			return projectpaths.Resolved{}, err
		}
		resolved.Abs = fullPath
		resolved.ScopeRel = resolvedRel
		return resolved, nil
	}
	return resolved, nil
}

func assertWritePath(
	ctx context.Context,
	boundary *sandbox.Boundary,
	tctx tools.ToolContext,
	relPath, profileID, tool string,
	deny func(string) error,
) (projectpaths.Resolved, error) {
	if sandbox.HasParentTraversal(relPath) {
		return projectpaths.Resolved{}, deny(filepath.ToSlash(relPath))
	}
	relSlash := filepath.ToSlash(relPath)
	resolved, err := projectpaths.ResolveWrite(ctx, boundary, tctx, relPath)
	if err != nil {
		return projectpaths.Resolved{}, writePathReject(ctx, boundary, tctx, relSlash, profileID, tool, err, deny)
	}
	if err := assertResolvedProfileWriteScope(ctx, boundary, tctx, resolved, relPath, tool); err != nil {
		return projectpaths.Resolved{}, writePathReject(ctx, boundary, tctx, relSlash, profileID, tool, err, deny)
	}
	return resolved, nil
}

func writePathReject(
	ctx context.Context,
	boundary *sandbox.Boundary,
	tctx tools.ToolContext,
	relSlash, profileID, tool string,
	err error,
	deny func(string) error,
) error {
	if reject := writeScopeReject(ctx, boundary, tctx, relSlash, profileID, tool, err); !errors.Is(reject, err) {
		return reject
	}
	var structured *toolrejection.ToolReject
	if errors.As(err, &structured) || toolrejection.HostRefusal(err) != nil {
		return err
	}
	return deny(relSlash)
}
