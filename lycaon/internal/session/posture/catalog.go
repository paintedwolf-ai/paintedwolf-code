package posture

import (
	"fmt"
	"strings"
	"sync"

	"github.com/lycaon/lycaon/config"
	"github.com/lycaon/lycaon/pkg/api"
)

// CatalogEntry holds one decoded posture entry from session-postures.yaml or a
// project posture overlay.
type CatalogEntry struct {
	ID                api.SessionPosture
	CommandEffects    []string
	CommandEffectsSet bool
	RequiresAgent     bool
	SurfaceTemplate   string
	Description       string
	Rules             []string
	Label             string
}

type catalogFile struct {
	Postures map[string]catalogEntryYAML `yaml:"postures"`
}

type catalogEntryYAML struct {
	CommandEffects  []string `yaml:"command_effects"`
	RequiresAgent   bool     `yaml:"requires_agent"`
	SurfaceTemplate string   `yaml:"surface_template"`
	Description     string   `yaml:"description"`
	Rules           []string `yaml:"rules"`
	Label           string   `yaml:"label"`
}

var (
	catalogMu   sync.Mutex
	catalogGen  uint64
	catalogData map[api.SessionPosture]CatalogEntry
	catalogErr  error
)

// DecodeCatalog decodes a session-postures YAML document using the single
// posture schema and validates every posture identifier against api.AllSessionPostureValues.
func DecodeCatalog(data []byte, source string) (map[api.SessionPosture]CatalogEntry, error) {
	var raw catalogFile
	if err := config.DecodeYAML(data, &raw); err != nil {
		return nil, err
	}
	entries := make(map[api.SessionPosture]CatalogEntry, len(raw.Postures))
	for id, item := range raw.Postures {
		id = strings.TrimSpace(id)
		if !ValidSessionPosture(id) {
			return nil, fmt.Errorf("%s: unknown posture %q", source, id)
		}
		p := api.SessionPosture(id)
		if _, dup := entries[p]; dup {
			return nil, fmt.Errorf("%s: duplicate posture %q", source, p)
		}
		entries[p] = CatalogEntry{
			ID:                p,
			CommandEffects:    append([]string(nil), item.CommandEffects...),
			CommandEffectsSet: item.CommandEffects != nil,
			RequiresAgent:     item.RequiresAgent,
			SurfaceTemplate:   strings.TrimSpace(item.SurfaceTemplate),
			Description:       strings.TrimSpace(item.Description),
			Rules:             append([]string(nil), item.Rules...),
			Label:             strings.TrimSpace(item.Label),
		}
	}
	return entries, nil
}

// LoadCatalog caches only immutable bundled catalogs. A disk overlay can
// change without a source swap.
func LoadCatalog() (map[api.SessionPosture]CatalogEntry, error) {
	catalogMu.Lock()
	defer catalogMu.Unlock()
	for {
		generation := config.SourceGeneration()
		if !config.SourceImmutable() {
			return loadShippedCatalog()
		}
		if generation == catalogGen && (catalogData != nil || catalogErr != nil) {
			return catalogData, catalogErr
		}
		data, err := loadShippedCatalog()
		if generation != config.SourceGeneration() || !config.SourceImmutable() {
			continue
		}
		catalogGen, catalogData, catalogErr = generation, data, err
		return data, err
	}
}

func loadShippedCatalog() (map[api.SessionPosture]CatalogEntry, error) {
	data, err := config.Read(config.SessionPostures)
	if err != nil {
		return nil, err
	}
	entries, err := DecodeCatalog(data, "session-postures")
	if err != nil {
		return nil, err
	}
	if len(entries) == 0 {
		return nil, fmt.Errorf("session-postures: postures required")
	}
	for _, p := range api.AllSessionPostureValues() {
		entry, ok := entries[p]
		if !ok {
			return nil, fmt.Errorf("session-postures: missing posture %q", p)
		}
		if entry.SurfaceTemplate == "" {
			return nil, fmt.Errorf("session-postures: posture %q missing surface_template", p)
		}
	}
	return entries, nil
}

// RequiresAgent reports whether entering posture p requires Agent mode rather than Ask mode.
func RequiresAgent(p api.SessionPosture) (bool, error) {
	if p == "" {
		return false, nil
	}
	entries, err := LoadCatalog()
	if err != nil {
		return true, err
	}
	entry, ok := entries[p]
	if !ok {
		return true, fmt.Errorf("session-postures: unknown posture %q", p)
	}
	return entry.RequiresAgent, nil
}

// SurfaceTemplate returns the declared coordinator surface template for posture p.
func SurfaceTemplate(p api.SessionPosture) (string, error) {
	entries, err := LoadCatalog()
	if err != nil {
		return "", err
	}
	entry, ok := entries[p]
	if !ok {
		return "", fmt.Errorf("session-postures: unknown posture %q", p)
	}
	return entry.SurfaceTemplate, nil
}
