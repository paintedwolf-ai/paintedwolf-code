package debugretention

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
)

const partMarker = ".part-"

// PartFile identifies one part of a multi-part capture log on disk.
type PartFile struct {
	Path   string
	Number int
}

// PartPath returns the path for the 1-based part number of basePath.
// Part 1 is basePath itself; later parts insert ".part-0002", ".part-0003", ...
// before the file extension.
func PartPath(basePath string, part int) string {
	if part <= 1 {
		return basePath
	}
	dir := filepath.Dir(basePath)
	base := filepath.Base(basePath)
	ext := filepath.Ext(base)
	stem := strings.TrimSuffix(base, ext)
	return filepath.Join(dir, fmt.Sprintf("%s%s%04d%s", stem, partMarker, part, ext))
}

// ParsePartName reports whether candidateName is a part of baseName and returns
// its 1-based part number.
func ParsePartName(baseName, candidateName string) (int, bool) {
	if baseName == "" || candidateName == "" {
		return 0, false
	}
	if candidateName == baseName {
		return 1, true
	}
	ext := filepath.Ext(baseName)
	stem := strings.TrimSuffix(baseName, ext)
	prefix := stem + partMarker
	if !strings.HasPrefix(candidateName, prefix) || !strings.HasSuffix(candidateName, ext) {
		return 0, false
	}
	numStr := candidateName[len(prefix) : len(candidateName)-len(ext)]
	part, ok := parsePartNumber(numStr)
	if !ok || part < 2 {
		return 0, false
	}
	return part, true
}

// ParseAnyPartName splits any capture filename into its canonical base filename
// and 1-based part number. Non-part filenames return (candidateName, 1, true).
func ParseAnyPartName(candidateName string) (baseName string, part int, ok bool) {
	if candidateName == "" {
		return "", 0, false
	}
	ext := filepath.Ext(candidateName)
	stem := strings.TrimSuffix(candidateName, ext)
	if idx := strings.LastIndex(stem, partMarker); idx > 0 {
		numStr := stem[idx+len(partMarker):]
		if n, valid := parsePartNumber(numStr); valid && n >= 2 {
			return stem[:idx] + ext, n, true
		}
	}
	return candidateName, 1, true
}

func parsePartNumber(s string) (int, bool) {
	if s == "" {
		return 0, false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return 0, false
		}
	}
	n, err := strconv.Atoi(s)
	if err != nil || n <= 0 {
		return 0, false
	}
	return n, true
}

// PartNumbers returns all existing part files for basePath in ascending part
// order. A missing directory or absent files yields an empty slice and nil error.
func PartNumbers(basePath string) ([]PartFile, error) {
	basePath = strings.TrimSpace(basePath)
	if basePath == "" {
		return nil, nil
	}
	dir := filepath.Dir(basePath)
	base := filepath.Base(basePath)
	entries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var parts []PartFile
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		if num, ok := ParsePartName(base, entry.Name()); ok {
			parts = append(parts, PartFile{
				Path:   filepath.Join(dir, entry.Name()),
				Number: num,
			})
		}
	}
	sort.Slice(parts, func(i, j int) bool {
		if parts[i].Number != parts[j].Number {
			return parts[i].Number < parts[j].Number
		}
		return parts[i].Path < parts[j].Path
	})
	return parts, nil
}

// Parts returns all existing part file paths for basePath in ascending part order.
func Parts(basePath string) ([]string, error) {
	parts, err := PartNumbers(basePath)
	if err != nil || len(parts) == 0 {
		return nil, err
	}
	out := make([]string, len(parts))
	for i, p := range parts {
		out[i] = p.Path
	}
	return out, nil
}
