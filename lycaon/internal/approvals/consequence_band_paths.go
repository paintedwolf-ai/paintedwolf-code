package approvals

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/lycaon/lycaon/config"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/securityoverlay"
)

// ConsequenceBandPaths holds canonical high-impact destinations.
type ConsequenceBandPaths struct {
	entries []string
	home    string
}

type consequenceBandFile struct {
	Paths map[string][]string `yaml:"consequence_band_paths"`
}

// LoadConsequenceBandPaths reads and normalizes the shipped consequence-band catalog.
func LoadConsequenceBandPaths() (ConsequenceBandPaths, error) {
	data, err := config.Read(config.ConsequenceBandPaths)
	if err != nil {
		return ConsequenceBandPaths{}, fmt.Errorf("read consequence-band paths: %w", err)
	}
	return parseConsequenceBandPathsYAML(data)
}

// LoadMergedConsequenceBandPaths adds the person's own destinations to the
// shipped ones. There is no project layer.
func LoadMergedConsequenceBandPaths(files *securityoverlay.DeviceFiles) (ConsequenceBandPaths, error) {
	host, err := LoadConsequenceBandPaths()
	if err != nil {
		return ConsequenceBandPaths{}, err
	}
	var device ConsequenceBandPaths
	var haveDevice bool
	files.Read(securityoverlay.HighRiskDestinations, func(data []byte) error {
		parsed, err := parseConsequenceBandPathsYAML(data)
		if err == nil {
			device, haveDevice = parsed, true
		}
		return err
	})
	if !haveDevice {
		return host, nil
	}
	return mergeConsequenceBandPaths(host, device), nil
}

// mergeConsequenceBandPaths only tightens: every path raises the band of an
// ask, so a device layer adds paths and never removes a shipped one.
func mergeConsequenceBandPaths(host, device ConsequenceBandPaths) ConsequenceBandPaths {
	home := host.home
	if home == "" {
		home = device.home
	}
	return ConsequenceBandPaths{entries: securityoverlay.Union(host.entries, device.entries), home: home}
}

func parseConsequenceBandPathsYAML(data []byte) (ConsequenceBandPaths, error) {
	var file consequenceBandFile
	if err := config.DecodeYAML(data, &file); err != nil {
		return ConsequenceBandPaths{}, fmt.Errorf("parse consequence-band paths: %w", err)
	}
	if len(file.Paths) == 0 {
		return ConsequenceBandPaths{}, fmt.Errorf("consequence_band_paths required")
	}
	home, _ := os.UserHomeDir()
	var paths []string
	for name, group := range file.Paths {
		for i, raw := range group {
			raw = strings.TrimSpace(raw)
			if raw == "" {
				continue
			}
			p, err := normalizeDestinationPath(raw, home)
			if err != nil {
				return ConsequenceBandPaths{}, &securityoverlay.EntryError{At: []any{"consequence_band_paths", name, i},
					Err: fmt.Errorf("sensitive destination %q: %w", raw, err)}
			}
			paths = append(paths, p)
		}
	}
	if len(paths) == 0 {
		return ConsequenceBandPaths{}, fmt.Errorf("consequence_band_paths: at least one path required")
	}
	return ConsequenceBandPaths{entries: paths, home: home}, nil
}

func normalizeDestinationPath(raw, home string) (string, error) {
	p, err := expandHomePath(raw, home)
	if err != nil {
		return "", err
	}
	return fspath.CanonicalPath(p), nil
}

func expandHomePath(raw, home string) (string, error) {
	raw = strings.TrimSpace(raw)
	switch {
	case raw == "":
		return "", fmt.Errorf("empty path")
	case raw == "~":
		if home == "" {
			return "", fmt.Errorf("home directory unavailable")
		}
		return home, nil
	case strings.HasPrefix(raw, "~/"):
		if home == "" {
			return "", fmt.Errorf("home directory unavailable")
		}
		return filepath.Join(home, raw[2:]), nil
	default:
		return filepath.Clean(raw), nil
	}
}

// Intersects reports whether root is at, under, or an ancestor of a catalog entry.
// Comparison uses path segments, not string prefixes.
func (d ConsequenceBandPaths) Intersects(root string) bool {
	root = strings.TrimSpace(root)
	if root == "" {
		return false
	}
	p, err := expandHomePath(root, d.home)
	if err != nil {
		return false
	}
	p = fspath.CanonicalPath(p)
	rootSegs := pathSegments(p)
	if len(rootSegs) == 0 {
		return false
	}
	for _, entry := range d.entries {
		if segmentsIntersect(rootSegs, pathSegments(entry)) {
			return true
		}
	}
	return false
}

func pathSegments(p string) []string {
	p = filepath.ToSlash(filepath.Clean(p))
	if p == "" || p == "." {
		return nil
	}
	p = strings.TrimPrefix(p, "/")
	if p == "" {
		return nil
	}
	return strings.Split(p, "/")
}

func segmentsIntersect(a, b []string) bool {
	if len(a) == 0 || len(b) == 0 {
		return false
	}
	shorter, longer := a, b
	if len(shorter) > len(longer) {
		shorter, longer = longer, shorter
	}
	for i, seg := range shorter {
		if !strings.EqualFold(seg, longer[i]) {
			return false
		}
	}
	return true
}
