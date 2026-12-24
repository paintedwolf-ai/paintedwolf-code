package webresearch

import (
	"fmt"
	"path/filepath"

	"github.com/lycaon/lycaon/internal/configdir"
	"github.com/lycaon/lycaon/internal/settingsfile"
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

// ConfigStore holds web research preferences.
type ConfigStore struct {
	file settingsfile.File[configFile]
}

// OpenConfigStore opens preferences; an absent file uses defaults.
func OpenConfigStore(path string) (*ConfigStore, error) {
	if path == "" {
		return nil, fmt.Errorf("web research config path required")
	}
	s := &ConfigStore{file: settingsfile.File[configFile]{Path: path, Decode: settingsfile.Lenient[configFile]}}
	if err := s.file.Check(); err != nil {
		return nil, err
	}
	return s, nil
}

func userConfigPath(name string) (string, error) {
	dir, err := configdir.UserConfigDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, name), nil
}

// Check reports whether the preferences can be read.
func (s *ConfigStore) Check() error { return s.file.Check() }

// prefs returns the preferences as they apply. While they cannot be read,
// nothing is searched or fetched ahead: search may have been turned off.
func (s *ConfigStore) prefs() configFile {
	present, err := s.file.Read()
	if err != nil {
		off := false
		return configFile{SearchEnabled: &off, Warming: &off, EnabledProviders: &[]string{}}
	}
	return present.Value
}

// ProviderSelection returns the saved provider set and whether it is explicit.
func (s *ConfigStore) ProviderSelection() ([]string, bool) {
	if s == nil {
		return nil, false
	}
	enabled := s.prefs().EnabledProviders
	if enabled == nil {
		return nil, false
	}
	return *enabled, true
}

// ProviderConfig returns stored extra fields for one provider id.
func (s *ConfigStore) ProviderConfig(id string) map[string]string {
	return s.prefs().ProviderOverrides[id]
}

// SearchEnabled reports whether web_search is allowed (true when unset).
func (s *ConfigStore) SearchEnabled() bool {
	if s == nil {
		return true
	}
	enabled := s.prefs().SearchEnabled
	return enabled == nil || *enabled
}

// ApplyPrefs updates warming, guess-domains, search enablement, and/or
// provider enablement.
func (s *ConfigStore) ApplyPrefs(warming *bool, guessDomains *bool, searchEnabled *bool, enabled []string) error {
	if s == nil {
		return fmt.Errorf("config store required")
	}
	return s.update(func(next *configFile) {
		if warming != nil {
			next.Warming = warming
			if !*warming {
				next.GuessDomains = warming
			}
		}
		if guessDomains != nil {
			next.GuessDomains = guessDomains
			if *guessDomains {
				next.Warming = guessDomains
			}
		}
		if searchEnabled != nil {
			next.SearchEnabled = searchEnabled
		}
		if enabled != nil {
			next.EnabledProviders = &enabled
		}
	})
}

func (s *ConfigStore) update(change func(*configFile)) error {
	_, err := s.file.Update(func(present settingsfile.Content[configFile]) (*configFile, error) {
		change(&present.Value)
		return &present.Value, nil
	})
	return err
}

// WarmingEnabled defaults on for a loaded store and off for a nil store.
func (s *ConfigStore) WarmingEnabled() bool {
	if s == nil {
		return false
	}
	warming := s.prefs().Warming
	return warming == nil || *warming
}

// GuessDomains defaults on when warming is enabled.
func (s *ConfigStore) GuessDomains() bool {
	if s == nil || !s.WarmingEnabled() {
		return false
	}
	guess := s.prefs().GuessDomains
	return guess == nil || *guess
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
	f := s.prefs().WarmingCaps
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
		if next.ProviderOverrides == nil {
			next.ProviderOverrides = make(map[string]map[string]string)
		}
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
