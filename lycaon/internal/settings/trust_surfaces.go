package settings

import (
	"path/filepath"

	"github.com/lycaon/lycaon/internal/configdir"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/projectcontrib"
	"github.com/lycaon/lycaon/internal/settingsfile"
)

const trustSurfacesFileName = "trust-surfaces.yaml"

// TrustSurfacesFile is the on-disk device overlay shape. A surface it does not
// name is on.
type TrustSurfacesFile struct {
	Enabled map[string]bool `yaml:"enabled,omitempty"`
}

// TrustSurfacesStore holds device trust switches.
type TrustSurfacesStore struct {
	file settingsfile.File[TrustSurfacesFile]
}

// NewTrustSurfacesStore opens the device overlay.
func NewTrustSurfacesStore() (*TrustSurfacesStore, error) {
	path, err := userTrustSurfacesPath()
	if err != nil {
		return nil, err
	}
	return NewTrustSurfacesStoreAt(path)
}

// NewTrustSurfacesStoreAt opens the overlay at path.
func NewTrustSurfacesStoreAt(path string) (*TrustSurfacesStore, error) {
	s := &TrustSurfacesStore{file: settingsfile.File[TrustSurfacesFile]{Path: path, Decode: decodeTrustSurfaces}}
	return s, s.file.Check()
}

func decodeTrustSurfaces(data []byte) (TrustSurfacesFile, error) {
	file, err := settingsfile.Lenient[TrustSurfacesFile](data)
	if err != nil {
		return file, err
	}
	return file, ValidateTrustSwitchIds(file.Enabled)
}

// DeviceEnabled reports whether a surface is on at the device level. An error
// means that is unknown, so the caller must not act on either answer.
func (s *TrustSurfacesStore) DeviceEnabled(id string) (bool, error) {
	if _, ok := projectcontrib.Lookup(id); !ok {
		return false, nil
	}
	file, err := s.file.Read()
	if err != nil {
		return false, err
	}
	on, named := file.Value.Enabled[id]
	return !named || on, nil
}

// Applies reports whether a surface affects the project.
func (s *TrustSurfacesStore) Applies(id string, p project.Project) (bool, error) {
	if !project.TrustEnabled(p, id) {
		return false, nil
	}
	return s.DeviceEnabled(id)
}

// PutEnabled saves the named switches and leaves every other one alone.
func (s *TrustSurfacesStore) PutEnabled(updates map[string]bool) error {
	if err := ValidateTrustSwitchIds(updates); err != nil {
		return err
	}
	_, err := s.file.Update(func(present settingsfile.Content[TrustSurfacesFile]) (*TrustSurfacesFile, error) {
		enabled := make(map[string]bool, len(present.Value.Enabled)+len(updates))
		for id, on := range present.Value.Enabled {
			enabled[id] = on
		}
		for id, on := range updates {
			enabled[id] = on
		}
		return &TrustSurfacesFile{Enabled: enabled}, nil
	})
	return err
}

func userTrustSurfacesPath() (string, error) {
	dir, err := configdir.UserConfigDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, trustSurfacesFileName), nil
}
