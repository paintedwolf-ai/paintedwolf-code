package posture

import (
	"fmt"
	"strings"
	"sync"

	"github.com/lycaon/lycaon/config"
	"github.com/lycaon/lycaon/pkg/api"
)

// CatalogEntry holds the posture metadata read by lightweight callers that
// should not depend on the full session/profiles subsystem.
type CatalogEntry struct {
	ID              api.SessionPosture
	RequiresAgent   bool
	SurfaceTemplate string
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
	catalogOnce sync.Once
	catalogData map[api.SessionPosture]CatalogEntry
	catalogErr  error
)

// LoadCatalog reads and caches the posture metadata declared in session-postures.yaml.
func LoadCatalog() (map[api.SessionPosture]CatalogEntry, error) {
	catalogOnce.Do(func() {
		catalogData, catalogErr = parseCatalog()
	})
	return catalogData, catalogErr
}

func parseCatalog() (map[api.SessionPosture]CatalogEntry, error) {
	data, err := config.Read(config.SessionPostures)
	if err != nil {
		return nil, err
	}
	var raw catalogFile
	if err := config.DecodeYAML(data, &raw); err != nil {
		return nil, err
	}
	entries := make(map[api.SessionPosture]CatalogEntry, len(raw.Postures))
	for id, item := range raw.Postures {
		id = strings.TrimSpace(id)
		if !ValidSessionPosture(id) {
			return nil, fmt.Errorf("session-postures: unknown posture %q", id)
		}
		p := api.SessionPosture(id)
		tmpl := strings.TrimSpace(item.SurfaceTemplate)
		if tmpl == "" {
			return nil, fmt.Errorf("session-postures: posture %q missing surface_template", id)
		}
		entries[p] = CatalogEntry{
			ID:              p,
			RequiresAgent:   item.RequiresAgent,
			SurfaceTemplate: tmpl,
		}
	}
	for _, p := range AllSessionPostures() {
		if _, ok := entries[p]; !ok {
			return nil, fmt.Errorf("session-postures: missing posture %q", p)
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
