package app

import (
	"context"
	"path/filepath"
	"strings"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/progress"
	"github.com/lycaon/lycaon/internal/protectedpath"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/sourceledger"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
)

// checkedContent is what one statement found of a check's subject.
type checkedContent struct {
	artifact progress.VerificationArtifact
	known    bool
}

type checkedContentKey struct {
	kind     progress.VerificationArtifactKind
	identity string
}

// checkContent reads the subject of a check as a verification of tctx would find
// it, once for each statement. It asks nobody and records no read: what is not
// open to the reader is unknown.
func checkContent(boundary *sandbox.Boundary, tctx tools.ToolContext) progress.ContentNow {
	return func(ctx context.Context, declared progress.VerificationArtifact) (progress.VerificationArtifact, bool, error) {
		key := checkedContentKey{declared.Kind, declared.Identity}
		found, release, err := recordrelations.Shared(ctx, key, func(ctx context.Context) (checkedContent, func(), error) {
			content, err := readCheckContent(ctx, boundary, tctx, declared)
			return content, func() {}, err
		})
		if err != nil {
			return progress.VerificationArtifact{}, false, err
		}
		release()
		return found.artifact, found.known, nil
	}
}

func readCheckContent(ctx context.Context, boundary *sandbox.Boundary, tctx tools.ToolContext, declared progress.VerificationArtifact) (checkedContent, error) {
	now := declared
	now.Version = ""
	switch declared.Kind {
	case progress.VerificationArtifactSourceTree:
		now.Version, now.Identity = sourceledger.VerificationState(ctx, tctx.Source.Observations, tools.HostWriteRoot(tctx))
		return checkedContent{artifact: now, known: now.Version != "" && now.Identity != ""}, ctx.Err()
	case progress.VerificationArtifactFile:
		if isProtectedCheckPath(declared.Identity) {
			return checkedContent{}, nil
		}
		ctx = tools.WithCommandReadObserver(ctx, func(context.Context, string, string) error { return nil })
		resolved, err := projectpaths.ResolveRead(ctx, boundary, tctx, declared.Identity)
		if err != nil {
			reject := toolrejection.AsToolReject(err)
			return checkedContent{artifact: now, known: reject != nil && reject.Code == policycode.ReadPathNotFound}, ctx.Err()
		}
		if resolvesToCredentialFile(declared.Identity, resolved) {
			return checkedContent{}, nil
		}
		stream, err := (native.ExecutionRevisions{Boundary: boundary}).OpenWalkedStream(ctx, tctx, resolved, nil, 0)
		if err != nil {
			reject := toolrejection.AsToolReject(err)
			return checkedContent{artifact: now, known: reject != nil && reject.Code == policycode.ReadPathNotFound}, ctx.Err()
		}
		now.Version = stream.Revision.ContentSHA256
		return checkedContent{artifact: now, known: true}, stream.Reader.Close()
	case progress.VerificationArtifactDeployment:
		// A deployment is not read from here.
	}
	return checkedContent{}, nil
}

func isProtectedCheckPath(path string) bool {
	slashed := filepath.ToSlash(path)
	return protectedpath.IsCredentialFile(slashed) || protectedpath.IsCredentialFile(strings.ToLower(slashed))
}

func resolvesToCredentialFile(declared string, resolved projectpaths.Resolved) bool {
	if isProtectedCheckPath(declared) || isProtectedCheckPath(resolved.ScopeRel) || isProtectedCheckPath(resolved.DisplayPath) {
		return true
	}
	target, err := filepath.EvalSymlinks(resolved.Abs)
	if err != nil {
		return false
	}
	if root, err := filepath.EvalSymlinks(resolved.Root.Path); err == nil {
		if rel, err := filepath.Rel(root, target); err == nil && rel != "" && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			if isProtectedCheckPath(rel) {
				return true
			}
		}
	}
	return isProtectedCheckPath(target)
}
