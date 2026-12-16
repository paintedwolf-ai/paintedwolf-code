package settings

import (
	"errors"
	"fmt"
	"io"
	"io/fs"

	"github.com/lycaon/lycaon/config"
	"github.com/lycaon/lycaon/internal/settingsoverlay"
)

// ErrProjectSettingsNeedRepair refuses a write over project settings content
// the host did not apply: saving would replace what the person wrote.
var ErrProjectSettingsNeedRepair = errors.New("project settings file has content that was not applied; fix it before saving")

// Shared overlay rejection codes: a file none of which applied, and keys a
// project cannot hold that were ignored while the rest applied.
const (
	ProjectSettingsUnreadable      = "project_unreadable"
	ProjectSettingsFieldsForbidden = "project_fields_forbidden"
)

// ProjectRejection is project settings content the host did not apply.
type ProjectRejection struct {
	Code   string
	Detail string
}

// readProjectFile loads one project settings file. A missing file is absent;
// a file that cannot be read or decoded is rejected, never silently skipped.
func readProjectFile[T any](projectDir, basename string, load func(path string) (T, error)) (T, bool, *ProjectRejection) {
	value, err := load(settingsoverlay.ProjectOverlayPath(projectDir, basename))
	switch {
	case err == nil:
		return value, true, nil
	case errors.Is(err, fs.ErrNotExist):
		var zero T
		return zero, false, nil
	default:
		var zero T
		return zero, false, &ProjectRejection{Code: ProjectSettingsUnreadable, Detail: fmt.Sprintf("%s: %v", settingsoverlay.Rel(basename), err)}
	}
}

// decodeProjectFile decodes strictly, so a misspelled key is refused rather
// than ignored. An empty file sets nothing.
func decodeProjectFile[T any](data []byte, target *T) error {
	if err := config.DecodeYAML(data, target); err != nil && !errors.Is(err, io.EOF) {
		return err
	}
	return nil
}

func rejections(r *ProjectRejection) []ProjectRejection {
	if r == nil {
		return nil
	}
	return []ProjectRejection{*r}
}
