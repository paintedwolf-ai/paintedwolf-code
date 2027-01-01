package settings

import (
	"fmt"
	"maps"
	"path/filepath"

	"gopkg.in/yaml.v3"

	"github.com/lycaon/lycaon/internal/configdir"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/projectcontrib"
	"github.com/lycaon/lycaon/internal/settingsoverlay"
)

const trustSurfacesFileName = "trust-surfaces.yaml"

// TrustSurfacesFile is the on-disk device overlay shape.
type TrustSurfacesFile struct {
	Enabled map[string]bool `yaml:"enabled,omitempty"`
}

// TrustSurfacesStore holds device trust switches.
type TrustSurfacesStore struct {
	file *settingsoverlay.DeviceFile[TrustSurfacesFile]
}

// NewTrustSurfacesStore loads the device overlay (defaults all enabled).
func NewTrustSurfacesStore() (*TrustSurfacesStore, error) {
	path, err := userTrustSurfacesPath()
	if err != nil {
		return nil, err
	}
	return NewTrustSurfacesStoreAt(path)
}

// NewTrustSurfacesStoreAt loads the overlay at path and writes the defaults
// where there is none.
func NewTrustSurfacesStoreAt(path string) (*TrustSurfacesStore, error) {
	file, err := settingsoverlay.OpenDeviceFile(path, func(data []byte) (TrustSurfacesFile, error) {
		var file TrustSurfacesFile
		if err := yaml.Unmarshal(data, &file); err != nil {
			return file, fmt.Errorf("parse trust surfaces: %w", err)
		}
		return file, ValidateTrustSwitchIds(file.Enabled)
	})
	if err != nil {
		return nil, err
	}
	s := &TrustSurfacesStore{file: file}
	return s, file.Update(func(current *TrustSurfacesFile) (*TrustSurfacesFile, error) {
		if current != nil {
			return nil, nil
		}
		return &TrustSurfacesFile{Enabled: defaultTrustEnabled()}, nil
	})
}

func defaultTrustEnabled() map[string]bool {
	rows := projectcontrib.Registry()
	out := make(map[string]bool, len(rows))
	for _, row := range rows {
		out[row.ID] = true
	}
	return out
}

// DeviceEnabled reports whether a surface is on at the device level.
func (s *TrustSurfacesStore) DeviceEnabled(id string) bool {
	_, ok := projectcontrib.Lookup(id)
	if !ok {
		return false
	}
	if file := s.file.Load(); file != nil {
		if on, set := file.Enabled[id]; set {
			return on
		}
	}
	return true
}

// Applies reports whether a surface affects the project.
func (s *TrustSurfacesStore) Applies(id string, p project.Project) bool {
	return s.DeviceEnabled(id) && project.TrustEnabled(p, id)
}

// PutEnabled merges partial device toggles and persists the overlay.
func (s *TrustSurfacesStore) PutEnabled(updates map[string]bool) error {
	if err := ValidateTrustSwitchIds(updates); err != nil {
		return err
	}
	return s.file.Update(func(current *TrustSurfacesFile) (*TrustSurfacesFile, error) {
		enabled := defaultTrustEnabled()
		if current != nil {
			maps.Copy(enabled, current.Enabled)
		}
		maps.Copy(enabled, updates)
		return &TrustSurfacesFile{Enabled: enabled}, nil
	})
}

func userTrustSurfacesPath() (string, error) {
	dir, err := configdir.UserConfigDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, trustSurfacesFileName), nil
}
