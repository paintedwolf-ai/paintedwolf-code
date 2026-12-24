package settings

import "github.com/lycaon/lycaon/internal/settingsfile"

// FileSummariesStore stores the device-wide File summaries switch.
type FileSummariesStore struct {
	file settingsfile.File[fileSummariesConfig]
}

type fileSummariesConfig struct {
	Enabled *bool `yaml:"enabled,omitempty"`
}

// NewFileSummariesStore opens the device setting. File summaries default on.
func NewFileSummariesStore() (*FileSummariesStore, error) {
	path, err := userFileSummariesPath()
	if err != nil {
		return nil, err
	}
	return NewFileSummariesStoreAt(path)
}

// NewFileSummariesStoreAt opens the setting at path.
func NewFileSummariesStoreAt(path string) (*FileSummariesStore, error) {
	store := &FileSummariesStore{file: settingsfile.File[fileSummariesConfig]{Path: path, Decode: settingsfile.Lenient[fileSummariesConfig]}}
	return store, store.file.Check()
}

// Enabled reports whether briefing endpoints may do work. An error is not
// "off": turning summaries off deletes the ones that exist.
func (s *FileSummariesStore) Enabled() (bool, error) {
	cfg, err := s.file.Read()
	if err != nil {
		return false, err
	}
	return cfg.Value.Enabled == nil || *cfg.Value.Enabled, nil
}

// PutEnabled persists the device switch.
func (s *FileSummariesStore) PutEnabled(enabled bool) error {
	_, err := s.file.Update(func(present settingsfile.Content[fileSummariesConfig]) (*fileSummariesConfig, error) {
		present.Value.Enabled = &enabled
		return &present.Value, nil
	})
	return err
}
