package confine

import (
	"os"
	"path/filepath"

	"github.com/lycaon/lycaon/internal/fspath"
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

// recoveryStorePins holds the folder around each existing store, so that a
// program cannot carry the store away. Moving the whole project keeps it in
// place within the project.
func recoveryStorePins(roots, writeRoots []string) []string {
	var pins []string
	for _, store := range recoveryStores(roots) {
		if info, err := os.Lstat(store); err != nil || !info.IsDir() {
			continue
		}
		if overlay := filepath.Dir(store); underAny(filepath.Dir(overlay), writeRoots) {
			pins = append(pins, overlay)
		}
	}
	return pins
}

// InRecoveryStore reports whether path lies in a project's recovery store.
func (s ControlPlaneAccessScope) InRecoveryStore(path string) bool {
	return underAny(fspath.CanonicalPath(path), recoveryStores(s.Roots))
}
