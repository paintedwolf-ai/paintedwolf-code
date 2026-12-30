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

// Invalidate drops cached merged scanner catalogs so the next Read reloads from disk.
func (r *SelectionReader) Invalidate() {
	if r == nil {
		return
	}
	r.mu.Lock()
	r.read = nil
	r.mu.Unlock()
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

func stampFile(path string) (fileStamp, error) {
	info, err := os.Stat(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return fileStamp{}, nil
		}
		return fileStamp{}, err
	}
	return fileStamp{modifiedNS: info.ModTime().UnixNano(), size: info.Size(), exists: true}, nil
}

// SelectionStamp changes whenever a file that selects scanners does.
func SelectionStamp(homeDir string, projectDirs []string) string {
	format := func(path string) string {
		stamp, err := stampFile(path)
		if err != nil {
			return "err:" + err.Error()
		}
		return fmt.Sprint(stamp)
	}
	stamps := []string{format(UserScannersPath(homeDir))}
	for _, dir := range projectDirs {
		stamps = append(stamps, format(ProjectScannersPath(dir)))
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
	var stamps [2]fileStamp
	var statErr error
	if stamps[0], statErr = stampFile(UserScannersPath(r.HomeDir)); statErr != nil {
		r.mu.Lock()
		fallback := r.read[""].cfg
		r.mu.Unlock()
		return fallback, &UnreadSelectionError{Cause: statErr}
	}
	if overlayDir != "" {
		if stamps[1], statErr = stampFile(ProjectScannersPath(overlayDir)); statErr != nil {
			r.mu.Lock()
			fallback := r.read[overlayDir].cfg
			if fallback == nil {
				fallback = r.read[""].cfg
			}
			r.mu.Unlock()
			return fallback, &UnreadSelectionError{Cause: statErr}
		}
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
