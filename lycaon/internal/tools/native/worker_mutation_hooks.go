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
	var pubErr *fseffect.PublicationError
	if errors.As(err, &pubErr) {
		return publicationOutcome(pubErr.Publication, err)
	}
	switch {
	case err == nil:
		return writeCommitted, nil
	case errors.Is(err, fseffect.ErrUnsupported):
		return writeUnchanged, err
	default:
		return writeUnconfirmed, err
	}
}

func publicationOutcome(pub fseffect.PublicationState, err error) (writeOutcome, error) {
	switch {
	case pub.Committed():
		return writeCommitted, err
	case pub == fseffect.PublicationUnknown:
		return writeUnconfirmed, err
	default:
		return writeUnchanged, err
	}
}

func beginWorkerEffect(tc tools.ToolContext) func(bool) {
	if !skipWorkerMutationHooks(tc) && tc.Source.WorkerCoord != nil {
		if settle := tc.Source.WorkerCoord.BeginWorkerEffect(tc.Identity.WorkerJobID); settle != nil {
			return settle
		}
	}
	return func(bool) {}
}

// Publication is independent of final synchronization and verification.
func publishReplacement(ctx context.Context, tc tools.ToolContext, path string, publish func() (fseffect.Result, error), deliver func()) (fseffect.Result, error) {
	settle := beginWorkerEffect(tc)
	result, err := publish()
	if result.Publication.Committed() {
		deliver()
		observeCommittedWorkerWrite(ctx, tc, path, result.SHA256, result.Bytes)
	}
	settle(false)
	return result, err
}

func applyWorkerEffect(ctx context.Context, tc tools.ToolContext, mutation agentMutation, apply func() (writeOutcome, error)) error {
	_, err := applyWorkerEffectOutcome(ctx, tc, mutation, apply)
	return err
}

func applyWorkerEffectOutcome(ctx context.Context, tc tools.ToolContext, mutation agentMutation, apply func() (writeOutcome, error)) (writeOutcome, error) {
	settle := beginWorkerEffect(tc)
	outcome, err := apply()
	if outcome == writeCommitted {
		observeCommittedWorkerWrite(ctx, tc, mutation.AbsPath, mutation.AfterSHA256, mutation.AfterSize)
		if mutation.FromAbsPath != "" {
			observeCommittedWorkerWrite(ctx, tc, mutation.FromAbsPath, "", 0)
		}
	}
	settle(outcome == writeUnconfirmed)
	return outcome, err
}

func observeCommittedWorkerWrite(ctx context.Context, tctx tools.ToolContext, absPath, sha256Hex string, size int64) {
	if skipWorkerMutationHooks(tctx) || tctx.Source.WorkerCoord == nil {
		return
	}
	root, rel, ok := tctx.SourceLocation(absPath)
	if !ok || root.ID == "" || rel == "" || rel == "." {
		beginWorkerEffect(tctx)(true)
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
