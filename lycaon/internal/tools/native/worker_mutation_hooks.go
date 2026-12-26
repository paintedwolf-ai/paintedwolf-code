package native

import (
	"context"
	"errors"
	"github.com/lycaon/lycaon/internal/fspath"
	"os"
	"strings"

	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
)

func skipWorkerMutationHooks(tctx tools.ToolContext) bool {
	return strings.TrimSpace(tctx.Identity.WorkerJobID) == ""
}

// An admitted target belongs to this operation, including any metadata
// applied to the same entry. A move needs one for each side.
type admittedTarget struct {
	mutationTarget
}

func admitMutation(ctx context.Context, tc tools.ToolContext, target mutationTarget) (*admittedTarget, error) {
	if !skipWorkerMutationHooks(tc) {
		if tc.Source.WorkerCoord == nil {
			return nil, errors.New("worker write coordinator unavailable")
		}
		if err := tc.Source.WorkerCoord.BeforeWorkerWrite(ctx, tc, projectpaths.WorkerWrite(ctx, tc, target.Abs)); err != nil {
			return nil, err
		}
	}
	return &admittedTarget{target}, nil
}

func afterWorkerMutation(ctx context.Context, tctx tools.ToolContext, relPath string) {
	if skipWorkerMutationHooks(tctx) || tctx.Source.WorkerCoord == nil {
		return
	}
	tctx.Source.WorkerCoord.AfterWorkerWrite(ctx, tctx, relPath)
}

func observeCommittedWorkerWrite(ctx context.Context, tctx tools.ToolContext, absPath, sha256Hex string, size int64) {
	if skipWorkerMutationHooks(tctx) || tctx.Source.WorkerCoord == nil {
		return
	}
	coord, ok := tctx.Source.WorkerCoord.(tools.WorkerObservationCoordinator)
	if !ok || coord == nil {
		return
	}
	rootID, rel := "primary", ""
	if root, locRel, located := tctx.SourceLocation(absPath); located {
		rootID, rel = root.ID, locRel
	}
	var modNS int64
	var ino, dev uint64
	if info, err := os.Lstat(absPath); err == nil {
		modNS = info.ModTime().UnixNano()
		if size == 0 {
			size = info.Size()
		}
		if observed := fspath.ObserveFile(info); observed.Known {
			ino, dev = observed.Identity.Inode, observed.Identity.Device
		}
	}
	coord.ObserveWorkerWrite(ctx, tctx, tools.WorkerFileObservationFacts{
		RootID: rootID, RelPath: rel, AbsPath: absPath,
		SHA256: sha256Hex, Size: size, ModTimeNS: modNS,
		Ino: ino, Dev: dev, Layer: "private", Complete: sha256Hex != "",
	})
}
