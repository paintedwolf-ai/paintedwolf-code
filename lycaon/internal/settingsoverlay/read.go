package settingsoverlay

import (
	"path/filepath"

	"github.com/lycaon/lycaon/internal/fseffect"
)

// ReadProjectFile reads a regular settings file from within the project's overlay.
func ReadProjectFile(root, name string) ([]byte, error) {
	return fseffect.ReadRegular(ProjectFile(root, name))
}

// ProjectFile anchors overlay access at the project, including the overlay folder itself.
func ProjectFile(root, name string) fseffect.Location {
	return fseffect.Location{Root: root, Rel: Rel(filepath.Base(name))}
}
