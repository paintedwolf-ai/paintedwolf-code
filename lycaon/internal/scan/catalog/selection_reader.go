package catalog

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"

	"github.com/lycaon/lycaon/internal/configdir"
)

// SelectionReader reads the device's scanner file and a project's. A project's
// file only switches the device's scanners on and off.
type SelectionReader struct {
	ModuleRoot string
	HomeDir    string
	// ProjectApplies reports whether a project's file is trusted. Nil trusts none.
	ProjectApplies func(ctx context.Context, projectDir string) (bool, error)

	// ApplyDevice installs adapters before publishing a changed device catalog.
	ApplyDevice func(*ScannerConfig) error

	mu   sync.Mutex
	read map[string]selectionRead
}

type selectionRead struct {
	stamps [2]string
	cfg    *ScannerConfig
}

func (f scannerFile) stamp() string {
	switch {
	case errors.Is(f.err, os.ErrNotExist):
		return "absent"
	case f.err != nil:
		return fmt.Sprintf("unread:%x", sha256.Sum256([]byte(f.err.Error())))
	default:
		return fmt.Sprintf("read:%x", sha256.Sum256(f.data))
	}
}

// SelectionStamp uses the same file contents as the selection cache.
func SelectionStamp(homeDir string, projectDirs []string) string {
	stamps := []string{readScannerFile(UserScannersPath(homeDir)).stamp()}
	for _, dir := range projectDirs {
		stamps = append(stamps, readScannerFile(ProjectScannersPath(dir)).stamp())
	}
	return strings.Join(stamps, "/")
}

// Reload rebuilds adapters after an explicit settings change.
func (r *SelectionReader) Reload() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	_, err := r.device(true)
	return err
}

func (r *SelectionReader) device(force bool) (scannerFile, error) {
	home := r.HomeDir
	if home == "" {
		var err error
		home, err = configdir.UserConfigDir()
		if err != nil {
			return scannerFile{}, err
		}
	}
	device := readScannerFile(UserScannersPath(home))
	stamps := [2]string{device.stamp()}
	if !force && r.read[""].stamps == stamps {
		return device, nil
	}
	cfg, _, err := loadScannerCatalog(r.ModuleRoot, "", r.HomeDir, func(string) (*ScannerConfig, error) {
		return device.decode()
	})
	if err != nil {
		return device, err
	}
	if r.ApplyDevice != nil {
		if err := r.ApplyDevice(cfg); err != nil {
			return device, err
		}
	}
	r.read = map[string]selectionRead{"": {stamps: stamps, cfg: cfg}}
	return device, nil
}

// Read keeps the last usable definitions when the selection is unknown.
// The bytes used for the cache key also supply the decoded overlay.
func (r *SelectionReader) Read(ctx context.Context, projectDir string) (*ScannerConfig, *UnreadSelectionError) {
	projectDir = strings.TrimSpace(projectDir)
	var applies bool
	var gateErr error
	if projectDir != "" && r.ProjectApplies != nil {
		applies, gateErr = r.ProjectApplies(ctx, projectDir)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	device, err := r.device(false)
	base := r.read[""].cfg
	if err != nil {
		if base == nil {
			var bundledErr error
			base, bundledErr = LoadScannerConfig()
			if bundledErr != nil {
				return nil, &UnreadSelectionError{Cause: bundledErr}
			}
		}
		return base, &UnreadSelectionError{Cause: err}
	}
	if gateErr != nil {
		return base, &UnreadSelectionError{Cause: fmt.Errorf("could not read the projects: %w", gateErr)}
	}
	if !applies {
		return base, nil
	}
	project := readScannerFile(ProjectScannersPath(projectDir))
	stamps := [2]string{r.read[""].stamps[0], project.stamp()}
	if last, ok := r.read[projectDir]; ok && last.stamps == stamps {
		return last.cfg, nil
	}
	cfg, rejected, err := loadScannerCatalog(r.ModuleRoot, projectDir, r.HomeDir, func(path string) (*ScannerConfig, error) {
		if path == device.path {
			return device.decode()
		}
		return project.decode()
	})
	if err != nil {
		return base, &UnreadSelectionError{Cause: err}
	}
	for _, row := range rejected {
		if row.Code == RejectProjectUnreadable {
			return cfg, &UnreadSelectionError{Cause: errors.New(row.Detail)}
		}
	}
	r.read[projectDir] = selectionRead{stamps: stamps, cfg: cfg}
	return cfg, nil
}
