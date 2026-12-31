package toolexecution

import (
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
// Files. What a call finds inside a folder it reads is judged as it is found.
func approvalPlaces(tool string, args map[string]any, tc tools.ToolContext, policyWrites []string) []projectroot.FilePlaces {
	files := filesFromArgs(tool, args, tc.Invocation.PathArguments, tc.Invocation.NativeOperation)
	targets := nativePathTargetsFromArgs(tool, args, tc.Invocation.NativeOperation)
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
			places = placesOfRead(abs, placer.Of)
		}
		out = append(out, places)
	}
	for _, path := range policyWrites {
		out = append(out, projectroot.FilePlaces{Own: placer.Of(path)})
	}
	return out
}

// storedObject reports a file, or a link to one, in a repository's storage.
func storedObject(abs string) bool {
	_, named := gitrepo.StoredObject(abs)
	_, reached := gitrepo.StoredObject(fspath.CanonicalPath(abs))
	return named || reached
}

// placesOfRead tells where the contents read from the file at abs belong. The
// host cannot tell it for an object in a repository's storage, so that counts
// as covered by every rule.
func placesOfRead(abs string, of func(string) []projectroot.Place) projectroot.FilePlaces {
	if storedObject(abs) {
		return projectroot.FilePlaces{Own: []projectroot.Place{hitl.UnplacedFile(abs)}, Within: func(yield func([]projectroot.Place) bool) { yield(nil) }}
	}
	return projectroot.FilePlaces{Own: of(abs)}
}
