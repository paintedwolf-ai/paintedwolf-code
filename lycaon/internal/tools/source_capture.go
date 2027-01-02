package tools

import (
	"path/filepath"
	"strings"

	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/projectroot"
)

// SourceCaptureLocation binds a disk pin to its physical and project coordinates.
// A file in the session's own scratch folder has no RootID; its Path is the
// address the session writes it with.
type SourceCaptureLocation struct {
	Disk        fseffect.Location
	RootID      string
	Path        string
	DisplayPath string
}

func (tc ToolContext) ResolveSourceCapture(sourceID string) (SourceCaptureLocation, bool) {
	identity, ok := strings.CutPrefix(sourceID, "disk:")
	if !ok {
		return SourceCaptureLocation{}, false
	}
	rootID, rel, ok := strings.Cut(identity, "/")
	if ok && rootID == "" {
		return tc.scratchCapture(filepath.FromSlash(rel))
	}
	if !ok || !filepath.IsLocal(rel) || rel == "." {
		return SourceCaptureLocation{}, false
	}
	var diskRoot string
	if rootID == projectroot.WorkerBranchRootID {
		diskRoot = tc.Source.WorkerBranchRoot
	} else {
		for _, root := range tc.Source.Roots {
			if root.ID == rootID {
				diskRoot = root.Path
				break
			}
		}
	}
	if diskRoot == "" {
		return SourceCaptureLocation{}, false
	}
	root, path, ok := tc.SourceLocation(filepath.Join(diskRoot, filepath.FromSlash(rel)))
	if !ok {
		return SourceCaptureLocation{}, false
	}
	return SourceCaptureLocation{
		Disk:   fseffect.Location{Root: diskRoot, Rel: filepath.FromSlash(rel)},
		RootID: root.ID, Path: path,
		DisplayPath: projectroot.Qualify(tc.Source.Roots, tc.Source.ActiveRootID, root, filepath.Join(root.Path, filepath.FromSlash(path))),
	}, true
}

// scratchCapture locates a file of the session's own scratch folder by its
// absolute path. Any other path outside the attached folders has no location here.
func (tc ToolContext) scratchCapture(abs string) (SourceCaptureLocation, bool) {
	areas := projectroot.SessionAreas{Scratch: tc.SessionAreas().Scratch}
	address, ok := areas.DisplayAbs(abs, "@")
	if !ok {
		return SourceCaptureLocation{}, false
	}
	_, rel, ok := projectroot.SessionAddress(address)
	if !ok || rel == "" {
		return SourceCaptureLocation{}, false
	}
	return SourceCaptureLocation{Disk: fseffect.Location{Root: areas.Scratch, Rel: filepath.FromSlash(rel)}, Path: address, DisplayPath: address}, true
}
