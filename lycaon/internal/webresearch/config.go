package webresearch

import (
	"fmt"
	"path/filepath"

	"gopkg.in/yaml.v3"

	"github.com/lycaon/lycaon/internal/configdir"
	"github.com/lycaon/lycaon/internal/settingsoverlay"
)

const webResearchConfig = "web-research-config.yaml"

type configFile struct {
	SearchEnabled     *bool                        `yaml:"search_enabled,omitempty"`
	EnabledProviders  *[]string                    `yaml:"search_providers,omitempty"`
	ProviderOverrides map[string]map[string]string `yaml:"providers"`
	Warming           *bool                        `yaml:"warming,omitempty"`
	GuessDomains      *bool                        `yaml:"guess_domains,omitempty"`
	WarmingCaps       warmingCapsFile              `yaml:"warming_caps,omitempty"`
}

type warmingCapsFile struct {
	SeedWarmsPerHour int `yaml:"seed_warms_per_hour,omitempty"`
	TurnHosts        int `yaml:"turn_hosts,omitempty"`
	TurnProbes       int `yaml:"turn_probes,omitempty"`
	SeedProbes       int `yaml:"seed_probes,omitempty"`
	ScheduledProbes  int `yaml:"scheduled_probes,omitempty"`
}

// WarmingMode controls background crawling and model seeding.
type WarmingMode string

const (
	WarmingOff       WarmingMode = "off"
	WarmingCrawlOnly WarmingMode = "crawl_only"
	WarmingFull      WarmingMode = "full"
)

// WarmCaps are the background-warming budgets, enforced by the Warmer.
type WarmCaps struct {
	SeedWarmsPerHour int
	TurnHosts        int
	TurnProbes       int
	SeedProbes       int
	ScheduledProbes  int
}

func defaultWarmCaps() WarmCaps {
	return WarmCaps{SeedWarmsPerHour: 8, TurnHosts: 3, TurnProbes: 4, SeedProbes: 8, ScheduledProbes: 24}
}

// ConfigStore persists web research preferences.
type ConfigStore struct {
	file *settingsoverlay.DeviceFile[configFile]
}

// OpenConfigStore loads preferences; an absent file uses defaults.
func OpenConfigStore(path string) (*ConfigStore, error) {
	if path == "" {
		return nil, fmt.Errorf("web research config path required")
	}
	file, err := settingsoverlay.OpenDeviceFile(path, func(data []byte) (configFile, error) {
		var raw configFile
		if err := yaml.Unmarshal(data, &raw); err != nil {
			return raw, fmt.Errorf("parse web research config: %w", err)
		}
		return raw, nil
	})
	if err != nil {
		return nil, err
	}
	return &ConfigStore{file: file}, nil
}

// stored returns the preferences in the file, which callers must not change.
func (s *ConfigStore) stored() configFile {
	if raw := s.file.Load(); raw != nil {
		return *raw
	}
	return configFile{}
}

// update saves the preferences after change, which may run again when another
// program saves them meanwhile.
func (s *ConfigStore) update(change func(next *configFile)) error {
	return s.file.Update(func(current *configFile) (*configFile, error) {
		var next configFile
		if current != nil {
			next = *current
		}
		next = cloneConfigFile(next)
		change(&next)
		return &next, nil
	})
}

func userConfigPath(name string) (string, error) {
	dir, err := configdir.UserConfigDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, name), nil
}

func cloneConfigFile(src configFile) configFile {
	out := src
	if src.SearchEnabled != nil {
		v := *src.SearchEnabled
		out.SearchEnabled = &v
	}
	if src.Warming != nil {
		v := *src.Warming
		out.Warming = &v
	}
	if src.GuessDomains != nil {
		v := *src.GuessDomains
		out.GuessDomains = &v
	}
	if src.EnabledProviders != nil {
		providers := append([]string(nil), (*src.EnabledProviders)...)
		out.EnabledProviders = &providers
	}
	out.ProviderOverrides = make(map[string]map[string]string, len(src.ProviderOverrides))
	for id, fields := range src.ProviderOverrides {
		copied := make(map[string]string, len(fields))
		for key, value := range fields {
			copied[key] = value
		}
		out.ProviderOverrides[id] = copied
	}
	return out
}

// ProviderSelection returns the saved provider set and whether it is explicit.
func (s *ConfigStore) ProviderSelection() ([]string, bool) {
	if s == nil {
		return nil, false
	}
	raw := s.stored()
	if raw.EnabledProviders == nil {
		return nil, false
	}
	return append([]string(nil), (*raw.EnabledProviders)...), true
}

// ProviderConfig returns stored extra fields for one provider id.
func (s *ConfigStore) ProviderConfig(id string) map[string]string {
	raw := s.stored()
	if raw.ProviderOverrides == nil {
		return nil
	}
	src := raw.ProviderOverrides[id]
	if len(src) == 0 {
		return nil
	}
	out := make(map[string]string, len(src))
	for k, v := range src {
		out[k] = v
	}
	return out
}

// SearchEnabled reports whether web_search is allowed (true when unset).
func (s *ConfigStore) SearchEnabled() bool {
	if s == nil {
		return true
	}
	raw := s.stored()
	if raw.SearchEnabled == nil {
		return true
	}
	return *raw.SearchEnabled
}

// ApplyPrefs updates warming, guess-domains, search enablement, and/or
// provider enablement.
func (s *ConfigStore) ApplyPrefs(warming *bool, guessDomains *bool, searchEnabled *bool, enabled []string) error {
	if s == nil {
		return fmt.Errorf("config store required")
	}
	return s.update(func(next *configFile) {
		if warming != nil {
			v := *warming
			next.Warming = &v
			if !v {
				off := false
				next.GuessDomains = &off
			}
		}
		if guessDomains != nil {
			v := *guessDomains
			next.GuessDomains = &v
			if v {
				on := true
				next.Warming = &on
			}
		}
		if searchEnabled != nil {
			enabledCopy := *searchEnabled
			next.SearchEnabled = &enabledCopy
		}
		if enabled != nil {
			providers := append([]string(nil), enabled...)
			next.EnabledProviders = &providers
		}
	})
}

// WarmingEnabled defaults on for a loaded store and off for a nil store.
func (s *ConfigStore) WarmingEnabled() bool {
	if s == nil {
		return false
	}
	raw := s.stored()
	if raw.Warming == nil {
		return true
	}
	return *raw.Warming
}

// GuessDomains defaults on when warming is enabled.
func (s *ConfigStore) GuessDomains() bool {
	if s == nil || !s.WarmingEnabled() {
		return false
	}
	raw := s.stored()
	if raw.GuessDomains == nil {
		return true
	}
	return *raw.GuessDomains
}

// Warming returns the derived warmer gate for crawl vs model-seed paths.
func (s *ConfigStore) Warming() WarmingMode {
	if !s.WarmingEnabled() {
		return WarmingOff
	}
	if s.GuessDomains() {
		return WarmingFull
	}
	return WarmingCrawlOnly
}

// WarmingCaps returns configured warming budgets with defaults filled in.
func (s *ConfigStore) WarmingCaps() WarmCaps {
	caps := defaultWarmCaps()
	if s == nil {
		return caps
	}
	raw := s.stored()
	f := raw.WarmingCaps
	if f.SeedWarmsPerHour > 0 {
		caps.SeedWarmsPerHour = f.SeedWarmsPerHour
	}
	if f.TurnHosts > 0 {
		caps.TurnHosts = f.TurnHosts
	}
	if f.TurnProbes > 0 {
		caps.TurnProbes = f.TurnProbes
	}
	if f.SeedProbes > 0 {
		caps.SeedProbes = f.SeedProbes
	}
	if f.ScheduledProbes > 0 {
		caps.ScheduledProbes = f.ScheduledProbes
	}
	return caps
}

// SetProviderConfig persists extra fields / endpoint for one catalog provider id.
func (s *ConfigStore) SetProviderConfig(id string, fields map[string]string) error {
	if s == nil {
		return fmt.Errorf("config store required")
	}
	return s.update(func(next *configFile) {
		if next.ProviderOverrides[id] == nil {
			next.ProviderOverrides[id] = make(map[string]string)
		}
		for k, v := range fields {
			if v == "" {
				delete(next.ProviderOverrides[id], k)
				continue
			}
			next.ProviderOverrides[id][k] = v
		}
		if len(next.ProviderOverrides[id]) == 0 {
			delete(next.ProviderOverrides, id)
		}
	})
}
