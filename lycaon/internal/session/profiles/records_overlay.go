package profiles

import (
	"errors"
	"fmt"
	"os"
	"slices"

	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/settingsoverlay"
)

// LoadRecordsOverlays reads and validates optional project records-overlay.yaml
// files from dirs in order, rejecting malformed YAML or unknown kinds.
func LoadRecordsOverlays(dirs []string) ([]sandbox.RecordsOverlay, error) {
	if len(dirs) == 0 {
		return nil, nil
	}
	if err := settingsoverlay.CheckFormats(dirs); err != nil {
		return nil, err
	}
	var overlays []sandbox.RecordsOverlay
	for _, dir := range dirs {
		path := settingsoverlay.ProjectOverlayPath(dir, settingsoverlay.BasenameRecordsOverlay)
		data, err := os.ReadFile(path) // #nosec G304 -- project overlay path under caller-validated settings root
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			return nil, fmt.Errorf("read %s: %w", path, err)
		}
		ov, err := sandbox.ParseRecordsOverlay(data)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", path, err)
		}
		overlays = append(overlays, ov)
	}
	return overlays, nil
}

// ApplyProjectRecordsOverlays loads optional project records overlays from dirs
// and narrows every profile in base via sandbox.NarrowProfileRecords.
func ApplyProjectRecordsOverlays(base []sandbox.ToolProfile, dirs []string) ([]sandbox.ToolProfile, error) {
	overlays, err := LoadRecordsOverlays(dirs)
	if err != nil {
		return nil, err
	}
	if len(overlays) == 0 {
		return slices.Clone(base), nil
	}
	out := slices.Clone(base)
	for _, ov := range overlays {
		for i := range out {
			narrowed, err := sandbox.NarrowProfileRecords(out[i], ov)
			if err != nil {
				return nil, err
			}
			out[i] = narrowed
		}
	}
	return out, nil
}
