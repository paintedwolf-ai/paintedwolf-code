package settings

import "github.com/lycaon/lycaon/internal/settingsfile"

// PowerStore stores the device power preference.
type PowerStore struct {
	file settingsfile.File[powerConfig]
}

type powerConfig struct {
	KeepAwakeWhileWorking *bool `yaml:"keep_awake_while_working,omitempty"`
}

// NewPowerStore opens the device preference.
func NewPowerStore() (*PowerStore, error) {
	path, err := userPowerPath()
	if err != nil {
		return nil, err
	}
	return OpenPowerStore(path)
}

// OpenPowerStore opens the preference at path.
func OpenPowerStore(path string) (*PowerStore, error) {
	store := &PowerStore{file: settingsfile.File[powerConfig]{Path: path, Decode: settingsfile.Lenient[powerConfig]}}
	return store, store.file.Check()
}

// KeepAwakeWhileWorking reports the device preference, on by default.
func (s *PowerStore) KeepAwakeWhileWorking() (bool, error) {
	cfg, err := s.file.Read()
	if err != nil {
		return false, err
	}
	return cfg.Value.KeepAwakeWhileWorking == nil || *cfg.Value.KeepAwakeWhileWorking, nil
}

// PutKeepAwakeWhileWorking persists the device preference.
func (s *PowerStore) PutKeepAwakeWhileWorking(enabled bool) error {
	_, err := s.file.Update(func(present settingsfile.Content[powerConfig]) (*powerConfig, error) {
		present.Value.KeepAwakeWhileWorking = &enabled
		return &present.Value, nil
	})
	return err
}
