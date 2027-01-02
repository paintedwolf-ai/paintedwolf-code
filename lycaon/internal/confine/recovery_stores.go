package confine

import (
	"os"
	"path/filepath"
	"slices"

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
		overlay := overlayIn(root)
		names, layer := leadingNames(root, overlay.entry, writeRoots), FloorAgentPolicy
		switch {
		case overlay.store != "":
			names, layer = append(names, leadingNames(root, overlay.store, writeRoots)...), FloorRecoveryStore
		case len(overlay.settings) == 0 || overlay.granted(grants):
			continue
		}
		for _, name := range names {
			out = append(out, fsMatch{literal: name, layer: layer, byName: true})
		}
	}
	return out
}

// maxLeadingLinks is how many links in a row the system follows at most.
const maxLeadingLinks = 40

// leadingNames are the entries through which root reaches what entry names:
// entry itself, and behind a link each further name with the folders above it.
// Each can be renamed on its own where its folder is writable.
func leadingNames(root, entry string, writeRoots []string) []string {
	var out []string
	for range maxLeadingLinks {
		for name := entry; underAny(filepath.Dir(name), writeRoots) && !fspath.PathAtOrUnder(root, name); name = filepath.Dir(name) {
			if !slices.Contains(out, name) {
				out = append(out, name)
			}
		}
		target, err := os.Readlink(entry)
		if err != nil {
			break
		}
		if !filepath.IsAbs(target) {
			target = filepath.Join(filepath.Dir(entry), target)
		}
		entry = filepath.Join(fspath.CanonicalPath(filepath.Dir(target)), filepath.Base(target))
	}
	return out
}

type overlayContent struct {
	// entry is the folder's name in the project, and folder where it leads.
	entry, folder string
	// store is the recovery store's name in the folder, when there is one.
	store string
	// settings are the files and folders in it that an agent-policy loader
	// reads; a folder ends in a separator.
	settings []string
}

func overlayIn(root string) overlayContent {
	entry := settingsoverlay.Dir(root)
	out := overlayContent{entry: entry, folder: fspath.CanonicalPath(entry)}
	store := filepath.Join(out.folder, filepath.Base(settingsoverlay.RecoveryDir(root)))
	if info, err := os.Stat(store); err == nil && info.IsDir() {
		out.store = store
	}
	for _, location := range protectedpath.AgentPolicyLocations() {
		if location.Name != "" {
			continue
		}
		path := location.Path(root)
		if filepath.Dir(path) != entry {
			continue
		}
		path = filepath.Join(out.folder, filepath.Base(path))
		if info, err := os.Lstat(path); err == nil {
			if info.IsDir() {
				path += string(filepath.Separator)
			}
			out.settings = append(out.settings, path)
		}
	}
	return out
}

// granted reports an approval for the folder itself, with everything in it.
func (o overlayContent) granted(grants []ProtectedPathGrant) bool {
	return slices.ContainsFunc(grants, func(g ProtectedPathGrant) bool { return g.Subtree && fspath.PathEqual(g.ResolvedPath, o.folder) })
}

// OverlaySettings lists the settings a change of folder itself would carry
// along, when folder is the overlay of a project in roots or a registered one.
// A folder with a recovery store lists none: no approval moves it.
func OverlaySettings(folder string, roots ...string) []string {
	folder = fspath.CanonicalPath(folder)
	for _, root := range agentPolicyRoots(roots) {
		if overlay := overlayIn(root); fspath.PathEqual(folder, overlay.folder) && overlay.store == "" {
			return overlay.settings
		}
	}
	return nil
}

// InRecoveryStore reports whether path lies in a project's recovery store.
func (s ControlPlaneAccessScope) InRecoveryStore(path string) bool {
	return underAny(fspath.CanonicalPath(path), recoveryStores(s.Roots))
}
