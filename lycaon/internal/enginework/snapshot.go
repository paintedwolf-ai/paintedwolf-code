package enginework

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"

	"gopkg.in/yaml.v3"

	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/workcount"
)

// SnapshotName is the runtime file the engine keeps in its profile directory
// while the profile opts in with diagnostics.work_snapshot.
const SnapshotName = "engine-work.json"

// SettingsName is the profile's general device settings file.
const SettingsName = "settings.yaml"

const snapshotMode = 0o600

// SnapshotEnabled reports the profile's diagnostics.work_snapshot setting. An
// absent file or key is off; other keys in the file are not read here.
func SnapshotEnabled(profileDir string) (bool, error) {
	raw, err := os.ReadFile(filepath.Join(profileDir, SettingsName))
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	var settings struct {
		Diagnostics struct {
			WorkSnapshot bool `yaml:"work_snapshot"`
		} `yaml:"diagnostics"`
	}
	if err := yaml.Unmarshal(raw, &settings); err != nil {
		return false, fmt.Errorf("%s: %w", SettingsName, err)
	}
	return settings.Diagnostics.WorkSnapshot, nil
}

// WriteSnapshots keeps path holding the current counts until ctx ends. It
// writes once at start and then once per batch of count changes, skipping a
// batch whose sequence it already wrote. It returns ctx's error.
func WriteSnapshots(ctx context.Context, path string) error {
	return writeSnapshots(ctx, path, nil)
}

func writeSnapshots(ctx context.Context, path string, written func(sequence int64)) error {
	last := int64(-1)
	for {
		if work := Read(); work.Sequence != last {
			raw, err := json.Marshal(work)
			if err != nil {
				return err
			}
			if _, err := fseffect.Replace(fseffect.ReplaceRequest{
				Location: fseffect.PathLocation(path),
				Source:   bytes.NewReader(raw),
				Mode:     snapshotMode,
				DirMode:  0o700,
			}); err != nil {
				return fmt.Errorf("write %s: %w", SnapshotName, err)
			}
			last = work.Sequence
			if written != nil {
				written(last)
			}
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-workcount.Changed():
		}
	}
}
