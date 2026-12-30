package native

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
)

// MkdirTool creates directories within write scope.
type MkdirTool struct {
	Boundary *sandbox.Boundary
}

// MkdirInput is one complete mkdir operation; missing parents are created.
type MkdirInput struct {
	Paths []string
	// Mode is an octal permission mode; empty gives the ordinary 755.
	Mode string
}

// MkdirResult retains requested directories and actual creations, including partial errors.
type MkdirResult struct {
	Created []string
	Effects int
}

// Mkdir creates each directory under scope, review and the source journal.
// It returns the directories it created, in order, also when a later one fails.
func (t *MkdirTool) Mkdir(ctx context.Context, in MkdirInput, tctx tools.ToolContext) (MkdirResult, error) {
	var result MkdirResult
	mode, err := mkdirMode(in.Mode)
	if err != nil {
		return result, err
	}
	prof := tctx.ProfileID()
	for _, relPath := range in.Paths {
		if err := ctx.Err(); err != nil {
			return result, err
		}
		relSlash := filepath.ToSlash(relPath)
		resolved, err := assertMkdirWritePath(ctx, t.Boundary, tctx, relPath, prof)
		if err != nil {
			return result, err
		}
		info, err := os.Lstat(resolved.Abs)
		if err == nil {
			if !info.IsDir() {
				return result, &toolrejection.ToolReject{Code: policycode.MkdirFileExists, Data: map[string]any{"path": relSlash}}
			}
		} else if !os.IsNotExist(err) {
			return result, fmt.Errorf("mkdir %s: %w", relPath, err)
		}
		count, err := mkdirAgentPath(ctx, tctx, resolvedMutationTarget(resolved), newEntryMode(mode))
		result.Effects += count
		if err == nil && info == nil && count > 0 {
			result.Created = append(result.Created, relSlash)
		}
		if err != nil {
			return result, fmt.Errorf("mkdir %s: %w", relPath, err)
		}
		afterSuccessfulMutationResolved(ctx, tctx, resolved)
	}
	return result, nil
}

// mkdirMode reads a named mode; zero stands for none.
func mkdirMode(spec string) (os.FileMode, error) {
	if spec == "" {
		return 0, nil
	}
	mode, err := parseOctalPermissionMode(spec)
	var denial *permissionModeDenial
	if errors.As(err, &denial) {
		return 0, &toolrejection.ToolReject{Code: policycode.MkdirModeDenied, Data: map[string]any{"mode": denial.mode, "chmod_allowed_modes": allowedPermissionModeNames()}}
	}
	return mode, err
}
