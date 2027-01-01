package native

import (
	"context"
	"fmt"
	"path/filepath"

	"github.com/lycaon/lycaon/internal/hostos"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/tools"
)

// ChownTool changes file ownership within write scope (POSIX uid/gid only).
type ChownTool struct {
	Boundary *sandbox.Boundary
}

type chownResult struct {
	Path      string
	UIDBefore int
	GIDBefore int
	UIDAfter  int
	GIDAfter  int
}

// ChownInput is one ownership change. UID and GID are resolved identities;
// a negative GID keeps each path's current group.
type ChownInput struct {
	Paths    []string
	UID, GID int
}

// ResolveChownIdentities applies the existing identity policy to numeric or
// named owner and group specifications.
func ResolveChownIdentities(owner, group string) (int, int, error) {
	return resolveChownIdentities(hostos.Host{}, owner, group)
}

// Chown changes each path's ownership under scope, review and the source
// journal, returning the paths already changed when one fails.
func (t *ChownTool) Chown(ctx context.Context, in ChownInput, tctx tools.ToolContext) ([]chownResult, error) {
	var results []chownResult
	prof := tctx.ProfileID()
	change := func(tctx tools.ToolContext, relPath string) error {
		target, uidBefore, gidBefore, err := assertChownTarget(ctx, t.Boundary, tctx, relPath, prof)
		if err != nil {
			return err
		}
		gid := in.GID
		if gid < 0 {
			gid = gidBefore
		}
		if err := chownAgentPath(ctx, tctx, target, in.UID, gid); err != nil {
			return fmt.Errorf("chown %s: %w", relPath, err)
		}
		results = append(results, chownResult{Path: filepath.ToSlash(relPath), UIDBefore: uidBefore, GIDBefore: gidBefore, UIDAfter: in.UID, GIDAfter: gid})
		return nil
	}
	ctx, err := ReviewBatch(ctx, tctx, in.Paths, change)
	if err != nil {
		return results, err
	}
	for _, relPath := range in.Paths {
		if err := ctx.Err(); err != nil {
			return results, err
		}
		if err := change(tctx, relPath); err != nil {
			return results, err
		}
	}
	return results, nil
}
