package toolexecution

import (
	"context"
	"os"
	"slices"

	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/gitrepo"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/tools"
)

// Unresolved entries remain empty so partial resolution cannot widen a grant.
func ResolvedApprovalFiles(tool string, args map[string]any, tc tools.ToolContext) []string {
	files := filesFromArgs(tool, args, tc.Invocation.PathArguments, tc.Invocation.NativeOperation)
	if len(files) == 0 {
		return nil
	}
	resolved := make([]string, len(files))
	for i, path := range files {
		abs, err := tools.ApprovalFilePath(tc, path)
		if err == nil {
			resolved[i] = fspath.CanonicalPath(abs)
		}
	}
	return resolved
}

// approvalPlaces tells where each file of an invocation lies, in the order of
// Files. A folder read by an operation that writes is read with its contents.
func approvalPlaces(ctx context.Context, tool string, args map[string]any, tc tools.ToolContext, policyWrites []string) []projectroot.FilePlaces {
	files := filesFromArgs(tool, args, tc.Invocation.PathArguments, tc.Invocation.NativeOperation)
	targets := nativePathTargetsFromArgs(tool, args, tc.Invocation.NativeOperation)
	writes := slices.ContainsFunc(targets, func(target hitl.NativePathTarget) bool { return target.Write })
	placer := tools.NewFilePlacer(tc)
	out := make([]projectroot.FilePlaces, 0, len(files)+len(policyWrites))
	for i, path := range files {
		abs, err := tools.ApprovalFilePath(tc, path)
		if err != nil {
			out = append(out, projectroot.FilePlaces{Own: []projectroot.Place{hitl.UnplacedFile(path)}})
			continue
		}
		places := projectroot.FilePlaces{Own: placer.Of(abs)}
		if i >= len(targets) || !targets[i].Write {
			places = placesOfRead(placer, abs)
		}
		if writes && i < len(targets) && !targets[i].Write {
			if info, err := os.Stat(abs); err == nil && info.IsDir() {
				places.Within = placer.Contents(ctx, abs, abs)
			}
		}
		out = append(out, places)
	}
	for _, path := range policyWrites {
		out = append(out, projectroot.FilePlaces{Own: placer.Of(path)})
	}
	return out
}

// placesOfRead tells where the contents read from the file at abs belong. The
// host cannot tell it for an object in a repository's storage, so that counts
// as covered by every rule.
func placesOfRead(placer tools.FilePlacer, abs string) projectroot.FilePlaces {
	if _, stored := gitrepo.StoredObject(abs); stored {
		return projectroot.FilePlaces{Own: []projectroot.Place{hitl.UnplacedFile(abs)}, Within: func(yield func([]projectroot.Place) bool) { yield(nil) }}
	}
	return projectroot.FilePlaces{Own: placer.Of(abs)}
}
