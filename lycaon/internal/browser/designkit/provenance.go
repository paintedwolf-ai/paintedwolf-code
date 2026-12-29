package designkit

import (
	"fmt"
	"strings"
	"sync"

	"github.com/lycaon/lycaon/config"
)

// FontProvenance records one bundled font's source and license.
type FontProvenance struct {
	Family      string `yaml:"family"`
	File        string `yaml:"file"`
	License     string `yaml:"license"`
	LicenseFile string `yaml:"license_file"`
	Source      string `yaml:"source"`
	Upstream    string `yaml:"upstream"`
	Copyright   string `yaml:"copyright"`
}

// IconProvenance records the bundled icon catalog's source and license.
type IconProvenance struct {
	License     string `yaml:"license"`
	LicenseFile string `yaml:"license_file"`
	Upstream    string `yaml:"upstream"`
	Package     string `yaml:"package"`
	Copyright   string `yaml:"copyright"`
	Note        string `yaml:"note"`
}

type provenanceDoc struct {
	KitVersion int              `yaml:"kit_version"`
	Origin     string           `yaml:"origin"`
	Fonts      []FontProvenance `yaml:"fonts"`
	Icons      IconProvenance   `yaml:"icons"`
}

func parseProvenance(data []byte, readFile func(string) ([]byte, error)) (map[string]FontProvenance, []FontProvenance, error) {
	var doc provenanceDoc
	if err := config.DecodeYAML(data, &doc); err != nil {
		return nil, nil, fmt.Errorf("parse provenance.yaml: %w", err)
	}
	if doc.KitVersion != 1 {
		return nil, nil, fmt.Errorf("provenance kit_version %d is unsupported", doc.KitVersion)
	}
	if strings.TrimSpace(doc.Origin) == "" {
		return nil, nil, fmt.Errorf("provenance origin is required")
	}
	if strings.TrimSpace(doc.Icons.License) == "" || strings.TrimSpace(doc.Icons.LicenseFile) == "" {
		return nil, nil, fmt.Errorf("icon provenance is incomplete")
	}
	if _, err := readFile(doc.Icons.LicenseFile); err != nil {
		return nil, nil, fmt.Errorf("read icon license: %w", err)
	}
	out := make(map[string]FontProvenance, len(doc.Fonts))
	seenNorm := make(map[string]int, len(doc.Fonts))
	for i, entry := range doc.Fonts {
		norm := strings.ToLower(strings.TrimSpace(entry.Family))
		if norm == "" {
			return nil, nil, fmt.Errorf("provenance row %d has empty font family", i)
		}
		if prev, exists := seenNorm[norm]; exists {
			return nil, nil, fmt.Errorf("duplicate provenance family %q at row %d (already declared at row %d as %q)", entry.Family, i, prev, doc.Fonts[prev].Family)
		}
		seenNorm[norm] = i
		out[entry.Family] = entry
	}
	return out, doc.Fonts, nil
}

func loadProvenanceFrom(readFile func(string) ([]byte, error)) (map[string]FontProvenance, error) {
	data, err := readFile("provenance.yaml")
	if err != nil {
		return nil, fmt.Errorf("read provenance.yaml: %w", err)
	}
	out, _, err := parseProvenance(data, readFile)
	if err != nil {
		return nil, err
	}
	return out, nil
}

var loadProvenance = sync.OnceValues(func() (map[string]FontProvenance, error) {
	return loadProvenanceFrom(readEmbedded)
})

// FontProvenanceFor returns the record for family.
func FontProvenanceFor(family string) (FontProvenance, error) {
	byFamily, err := loadProvenance()
	if err != nil {
		return FontProvenance{}, err
	}
	entry, ok := byFamily[family]
	if !ok {
		return FontProvenance{}, fmt.Errorf("no provenance for font %q", family)
	}
	return entry, nil
}
