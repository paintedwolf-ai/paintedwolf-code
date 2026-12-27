package native

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"

	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
)

func skipWorkerMutationHooks(tctx tools.ToolContext) bool {
	return strings.TrimSpace(tctx.Identity.WorkerJobID) == ""
}

func beforeWorkerMutation(ctx context.Context, tctx tools.ToolContext, relPath string) error {
	if skipWorkerMutationHooks(tctx) || tctx.Source.WorkerCoord == nil {
		return nil
	}
	// Native commands address physical paths; coordination reserves logical paths.
	if filepath.IsAbs(relPath) {
		resolved, err := projectpaths.ResolveWrite(ctx, nil, tctx, relPath)
		if err != nil {
			return err
		}
		relPath = resolved.DisplayPath
	}
	return tctx.Source.WorkerCoord.BeforeWorkerWrite(ctx, tctx, relPath)
}

type writeOutcome uint8

const (
	writeUnconfirmed writeOutcome = iota
	writeUnchanged
	writeCommitted
)

// Some operations return only an error, even when synchronization failed
// after the entry changed. Never infer a path or completeness from that error.
func entryOutcome(err error) (writeOutcome, error) {
	switch {
	case err == nil:
		return writeCommitted, nil
	case errors.Is(err, fseffect.ErrUnsupported):
		return writeUnchanged, err
	default:
		return writeUnconfirmed, err
	}
}

func applyWorkerEffect(ctx context.Context, tc tools.ToolContext, mutation agentMutation, apply func() (writeOutcome, error)) error {
	if skipWorkerMutationHooks(tc) || tc.Source.WorkerCoord == nil {
		_, err := apply()
		return err
	}
	settle := tc.Source.WorkerCoord.BeginWorkerEffect(tc.Identity.WorkerJobID)
	outcome, err := apply()
	if outcome == writeCommitted {
		observeCommittedWorkerWrite(ctx, tc, mutation.AbsPath, mutation.AfterSHA256, mutation.AfterSize)
		if mutation.FromAbsPath != "" {
			observeCommittedWorkerWrite(ctx, tc, mutation.FromAbsPath, "", 0)
		}
	}
	if settle != nil {
		settle(outcome == writeUnconfirmed)
	}
	return err
}

func observeCommittedWorkerWrite(ctx context.Context, tctx tools.ToolContext, absPath, sha256Hex string, size int64) {
	if skipWorkerMutationHooks(tctx) || tctx.Source.WorkerCoord == nil {
		return
	}
	root, rel, ok := tctx.SourceLocation(absPath)
	if !ok {
		return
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
	tctx.Source.WorkerCoord.AfterWorkerWrite(ctx, tctx, tools.WorkerFileObservationFacts{
		RootID: root.ID, RelPath: rel, AbsPath: absPath,
		SHA256: sha256Hex, Size: size, ModTimeNS: modNS,
		Ino: ino, Dev: dev, Layer: "private", Complete: sha256Hex != "",
	})
}
