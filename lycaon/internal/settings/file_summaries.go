package settings

import (
	"fmt"

	"gopkg.in/yaml.v3"

	"github.com/lycaon/lycaon/internal/settingsoverlay"
)

// FileSummariesStore stores the device-wide File summaries switch.
type FileSummariesStore struct {
	file *settingsoverlay.DeviceFile[fileSummariesConfig]
}

type fileSummariesConfig struct {
	Enabled *bool `yaml:"enabled,omitempty"`
}

// NewFileSummariesStore loads the device setting. File summaries default on.
func NewFileSummariesStore() (*FileSummariesStore, error) {
	path, err := userFileSummariesPath()
	if err != nil {
		return nil, err
	}
	return NewFileSummariesStoreAt(path)
}

// NewFileSummariesStoreAt loads the setting at path.
func NewFileSummariesStoreAt(path string) (*FileSummariesStore, error) {
	file, err := settingsoverlay.OpenDeviceFile(path, func(data []byte) (fileSummariesConfig, error) {
		var cfg fileSummariesConfig
		if err := yaml.Unmarshal(data, &cfg); err != nil {
			return cfg, fmt.Errorf("parse File summaries settings: %w", err)
		}
		return cfg, nil
	})
	if err != nil {
		return nil, err
	}
	return &FileSummariesStore{file: file}, nil
}

// Enabled reports whether briefing endpoints may do work.
func (s *FileSummariesStore) Enabled() bool {
	if s == nil {
		return true
	}
	cfg := s.file.Load()
	return cfg == nil || cfg.Enabled == nil || *cfg.Enabled
}

// PutEnabled persists the device switch.
func (s *FileSummariesStore) PutEnabled(enabled bool) error {
	if s == nil {
		return fmt.Errorf("file summaries settings are not configured")
	}
	return s.file.Update(func(*fileSummariesConfig) (*fileSummariesConfig, error) {
		return &fileSummariesConfig{Enabled: &enabled}, nil
	})
}
