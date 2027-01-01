package confine

import (
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/protectedpath"
	"github.com/lycaon/lycaon/internal/settingsoverlay"
)

// recoveryStores lists where the host keeps what restores a project, for roots
// and every registered project, whether or not the folder exists yet.
func recoveryStores(roots []string) []string {
	var out []string
	for _, root := range agentPolicyRoots(roots) {
		out = append(out, fspath.CanonicalPath(settingsoverlay.RecoveryDir(root)))
	}
	return out
}

// heldOverlays holds each project's overlay folder where it is while it carries
// a recovery store or settings nobody approved to change, so that a program
// cannot carry them away. An AGENTS.md below the folder is not looked for.
// Moving the whole project keeps both in place within it.
func heldOverlays(roots, writeRoots []string, grants []ProtectedPathGrant) []fsMatch {
	var out []fsMatch
	for _, root := range agentPolicyRoots(roots) {
		overlay, carries := overlayIn(root)
		if !underAny(filepath.Dir(overlay), writeRoots) {
			continue
		}
		switch {
		case carries.store:
			out = append(out, fsMatch{literal: overlay, layer: FloorRecoveryStore, byName: true})
		case slices.ContainsFunc(carries.settings, func(path string) bool { return !grantedForChange(path, grants) }):
			out = append(out, fsMatch{literal: overlay, layer: FloorAgentPolicy, byName: true})
		}
	}
	return out
}

type overlayContent struct {
	store bool
	// settings are the files and folders in it that an agent-policy loader
	// reads; a folder ends in a separator.
	settings []string
}

func overlayIn(root string) (string, overlayContent) {
	store := fspath.CanonicalPath(settingsoverlay.RecoveryDir(root))
	overlay := filepath.Dir(store)
	info, err := os.Lstat(store)
	content := overlayContent{store: err == nil && info.IsDir()}
	for _, location := range protectedpath.AgentPolicyLocations() {
		if location.Name != "" {
			continue
		}
		path := fspath.CanonicalPath(location.Path(root))
		if filepath.Dir(path) != overlay {
			continue
		}
		if info, err := os.Lstat(path); err == nil {
			if info.IsDir() {
				path += string(filepath.Separator)
			}
			content.settings = append(content.settings, path)
		}
	}
	return overlay, content
}

func grantedForChange(path string, grants []ProtectedPathGrant) bool {
	whole := strings.HasSuffix(path, string(filepath.Separator))
	path = filepath.Clean(path)
	return slices.ContainsFunc(grants, func(g ProtectedPathGrant) bool {
		if g.Subtree {
			return PathAtOrUnder(path, g.ResolvedPath)
		}
		return !whole && PathEqual(path, g.ResolvedPath)
	})
}

// OverlaySettings lists the settings a change of folder itself would carry
// along, when folder is the overlay of a project in roots or a registered one.
// A folder with a recovery store lists none: no approval moves it.
func OverlaySettings(folder string, roots ...string) []string {
	folder = fspath.CanonicalPath(folder)
	for _, root := range agentPolicyRoots(roots) {
		if overlay, content := overlayIn(root); PathEqual(folder, overlay) && !content.store {
			return content.settings
		}
	}
	return nil
}

// InRecoveryStore reports whether path lies in a project's recovery store.
func (s ControlPlaneAccessScope) InRecoveryStore(path string) bool {
	return underAny(fspath.CanonicalPath(path), recoveryStores(s.Roots))
}
