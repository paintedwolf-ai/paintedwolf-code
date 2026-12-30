package settingsoverlay

import (
	"io"
	"path/filepath"

	"github.com/lycaon/lycaon/internal/fseffect"
)

// ReadProjectFile reads a regular settings file from within the project's overlay.
func ReadProjectFile(root, name string) ([]byte, error) {
	file, err := fseffect.OpenRead(fseffect.Location{Root: root, Rel: Rel(filepath.Base(name))})
	if err != nil {
		return nil, err
	}
	defer func() { _ = file.Close() }()
	info, err := file.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fseffect.ErrInvalidPath
	}
	return io.ReadAll(file)
}
