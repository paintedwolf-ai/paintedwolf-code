package catalog

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
)

// SelectionReader reads the device's scanner file and a project's. A project's
// file only switches the device's scanners on and off.
type SelectionReader struct {
	ModuleRoot string
	HomeDir    string
	// ProjectApplies reports whether a project's file is trusted. Nil trusts none.
	ProjectApplies func(ctx context.Context, projectDir string) (bool, error)

	mu   sync.Mutex
	read map[string]selectionRead
}

// selectionRead is one merged catalog and the file stamps it was read from.
type selectionRead struct {
	stamps [2]fileStamp
	cfg    *ScannerConfig
}

type fileStamp struct {
	modifiedNS int64
	size       int64
	exists     bool
}

func stampFile(path string) fileStamp {
	info, err := os.Stat(path)
	if err != nil {
		return fileStamp{}
	}
	return fileStamp{modifiedNS: info.ModTime().UnixNano(), size: info.Size(), exists: true}
}

// SelectionStamp changes whenever a file that selects scanners does.
func SelectionStamp(homeDir string, projectDirs []string) string {
	stamps := []fileStamp{stampFile(UserScannersPath(homeDir))}
	for _, dir := range projectDirs {
		stamps = append(stamps, stampFile(ProjectScannersPath(dir)))
	}
	return fmt.Sprint(stamps)
}

// Read returns the scanner definitions with their selection. When the selection
// can't be read, it returns the cause and the last definitions that could be;
// their Enabled then says nothing.
func (r *SelectionReader) Read(ctx context.Context, projectDir string) (*ScannerConfig, *UnreadSelectionError) {
	overlayDir := ""
	var gateErr error
	if projectDir = strings.TrimSpace(projectDir); projectDir != "" && r.ProjectApplies != nil {
		var applies bool
		if applies, gateErr = r.ProjectApplies(ctx, projectDir); applies {
			overlayDir = projectDir
		}
	}
	stamps := [2]fileStamp{stampFile(UserScannersPath(r.HomeDir))}
	if overlayDir != "" {
		stamps[1] = stampFile(ProjectScannersPath(overlayDir))
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	last, ok := r.read[overlayDir]
	if !ok || last.stamps != stamps {
		cfg, rejected, err := LoadMergedScannerCatalog(r.ModuleRoot, overlayDir, r.HomeDir)
		if err != nil {
			return r.read[""].cfg, &UnreadSelectionError{Cause: err}
		}
		for _, row := range rejected {
			if row.Code == RejectProjectUnreadable {
				return cfg, &UnreadSelectionError{Cause: errors.New(row.Detail)}
			}
		}
		last = selectionRead{stamps: stamps, cfg: cfg}
		if r.read == nil {
			r.read = make(map[string]selectionRead)
		}
		r.read[overlayDir] = last
	}
	if gateErr != nil {
		return last.cfg, &UnreadSelectionError{Cause: fmt.Errorf("could not read the projects: %w", gateErr)}
	}
	return last.cfg, nil
}
