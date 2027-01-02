package settings

import (
	"fmt"

	"gopkg.in/yaml.v3"

	"github.com/lycaon/lycaon/internal/settingsoverlay"
)

// PowerStore stores the device power preference.
type PowerStore struct {
	file *settingsoverlay.DeviceFile[powerConfig]
}

type powerConfig struct {
	KeepAwakeWhileWorking *bool `yaml:"keep_awake_while_working,omitempty"`
}

// NewPowerStore loads the device preference.
func NewPowerStore() (*PowerStore, error) {
	path, err := userPowerPath()
	if err != nil {
		return nil, err
	}
	return OpenPowerStore(path)
}

// OpenPowerStore loads the preference at path.
func OpenPowerStore(path string) (*PowerStore, error) {
	file, err := settingsoverlay.OpenDeviceFile(path, func(data []byte) (powerConfig, error) {
		var cfg powerConfig
		if err := yaml.Unmarshal(data, &cfg); err != nil {
			return cfg, fmt.Errorf("parse power settings: %w", err)
		}
		return cfg, nil
	})
	if err != nil {
		return nil, err
	}
	return &PowerStore{file: file}, nil
}

// KeepAwakeWhileWorking reports the persisted device preference.
func (s *PowerStore) KeepAwakeWhileWorking() bool {
	if s == nil {
		return true
	}
	cfg := s.file.Load()
	return cfg == nil || cfg.KeepAwakeWhileWorking == nil || *cfg.KeepAwakeWhileWorking
}

// PutKeepAwakeWhileWorking persists the device preference.
func (s *PowerStore) PutKeepAwakeWhileWorking(enabled bool) error {
	if s == nil {
		return fmt.Errorf("power settings are not configured")
	}
	return s.file.Update(func(*powerConfig) (*powerConfig, error) {
		return &powerConfig{KeepAwakeWhileWorking: &enabled}, nil
	})
}
