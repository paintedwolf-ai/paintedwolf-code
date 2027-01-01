package settings

import (
	"errors"
	"fmt"
	"path/filepath"
	"sync"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/lycaon/lycaon/internal/configdir"
	"github.com/lycaon/lycaon/internal/pricing"
	"github.com/lycaon/lycaon/internal/settingsoverlay"
)

// ErrPricingNoSource is returned when enabling tracking with zero enabled sources.
var ErrPricingNoSource = errors.New("enable at least one pricing source before turning cost tracking on")

// ErrPricingMultipleSources is returned when more than one pricing source is selected.
var ErrPricingMultipleSources = errors.New("pricing permits at most one selected source")

// ErrPricingSourceDisabled is returned when explicitly refreshing a disabled feed.
var ErrPricingSourceDisabled = errors.New("pricing source is disabled")

// ErrPricingUnknownSource reports an unknown pricing source.
var ErrPricingUnknownSource = errors.New("unknown pricing source")

// ErrCostTrackingDisabled is returned when refresh requires active tracking.
var ErrCostTrackingDisabled = errors.New("cost tracking is disabled")

// PricingSourcePref is one catalog source selection row.
type PricingSourcePref struct {
	ID      string `yaml:"id" json:"id"`
	Enabled bool   `yaml:"enabled" json:"enabled"`
}

// PricingUserOverlay is persisted at ~/.config/paintedwolf/pricing.yaml.
type PricingUserOverlay struct {
	CostTrackingEnabled *bool               `yaml:"cost_tracking_enabled,omitempty"`
	CostTrackingSince   *time.Time          `yaml:"cost_tracking_since,omitempty"`
	Sources             []PricingSourcePref `yaml:"sources,omitempty"`
}

// PricingEffective is the merged settings view for API and runtime.
type PricingEffective struct {
	CostTrackingEnabled bool
	CostTrackingSince   *time.Time
	Sources             []PricingSourcePref
}

// PricingStore loads the feed catalog and optional global user overlay.
type PricingStore struct {
	mu      sync.RWMutex
	catalog []pricing.SourceConfig
	global  *settingsoverlay.DeviceFile[PricingUserOverlay]
	now     func() time.Time
}

// NewPricingStore loads the catalog and device overlay.
func NewPricingStore() (*PricingStore, error) {
	globalPath, err := userPricingPath()
	if err != nil {
		return nil, err
	}
	return NewPricingStoreAt(globalPath)
}

// NewPricingStoreAt loads the overlay at globalPath.
func NewPricingStoreAt(globalPath string) (*PricingStore, error) {
	cfg, err := pricing.LoadSourcesConfig()
	if err != nil {
		return nil, fmt.Errorf("pricing catalog: %w", err)
	}
	catalog := append([]pricing.SourceConfig(nil), cfg.Sources...)
	store := &PricingStore{
		catalog: catalog,
		now:     func() time.Time { return time.Now().UTC() },
	}
	store.global, err = settingsoverlay.OpenDeviceFile(globalPath, func(data []byte) (PricingUserOverlay, error) {
		var overlay PricingUserOverlay
		if err := yaml.Unmarshal(data, &overlay); err != nil {
			return overlay, fmt.Errorf("parse global pricing: %w", err)
		}
		if err := store.validateOverlay(overlay); err != nil {
			return overlay, fmt.Errorf("validate global pricing: %w", err)
		}
		return overlay, nil
	})
	if err != nil {
		return nil, err
	}
	return store, nil
}

// SetClock selects the timestamp source.
func (s *PricingStore) SetClock(now func() time.Time) {
	if now == nil {
		return
	}
	s.mu.Lock()
	s.now = now
	s.mu.Unlock()
}

// Catalog returns bundled feed entries in catalog order.
func (s *PricingStore) Catalog() []pricing.SourceConfig {
	out := make([]pricing.SourceConfig, len(s.catalog))
	copy(out, s.catalog)
	return out
}

// Effective returns merged pricing settings.
// With no device overlay, tracking is on and the first catalog source is selected.
func (s *PricingStore) Effective() PricingEffective { return s.effective(s.global.Load()) }

func (s *PricingStore) effective(overlay *PricingUserOverlay) PricingEffective {
	if overlay == nil {
		return s.defaultEffective()
	}

	enabled := false
	var since *time.Time
	if overlay.CostTrackingEnabled != nil {
		enabled = *overlay.CostTrackingEnabled
	}
	if overlay.CostTrackingSince != nil && enabled {
		t := overlay.CostTrackingSince.UTC()
		since = &t
	}

	prefByID := map[string]PricingSourcePref{}
	for _, p := range overlay.Sources {
		if p.ID == "" {
			continue
		}
		prefByID[p.ID] = p
	}

	sources := make([]PricingSourcePref, 0, len(s.catalog))
	for _, ent := range s.catalog {
		pref, ok := prefByID[ent.ID]
		sources = append(sources, PricingSourcePref{ID: ent.ID, Enabled: ok && pref.Enabled})
	}

	return PricingEffective{
		CostTrackingEnabled: enabled,
		CostTrackingSince:   since,
		Sources:             sources,
	}
}

func (s *PricingStore) defaultEffective() PricingEffective {
	sources := make([]PricingSourcePref, 0, len(s.catalog))
	for i, ent := range s.catalog {
		sources = append(sources, PricingSourcePref{ID: ent.ID, Enabled: i == 0})
	}
	return PricingEffective{
		CostTrackingEnabled: true,
		Sources:             sources,
	}
}

// PutGlobal validates and persists the overlay, stamping cost_tracking_since.
func (s *PricingStore) PutGlobal(overlay PricingUserOverlay) error {
	return s.UpdateGlobal(func(PricingEffective) PricingUserOverlay { return overlay })
}

// UpdateGlobal saves the overlay that change makes of the present settings,
// stamping cost_tracking_since. It may run again when another program saves
// them meanwhile.
func (s *PricingStore) UpdateGlobal(change func(current PricingEffective) PricingUserOverlay) error {
	s.mu.RLock()
	now := s.now().UTC()
	s.mu.RUnlock()
	return s.global.Update(func(global *PricingUserOverlay) (*PricingUserOverlay, error) {
		overlay := change(s.effective(global))
		if err := s.validateOverlay(overlay); err != nil {
			return nil, err
		}
		if overlay.CostTrackingEnabled == nil {
			overlay.CostTrackingEnabled = boolPtr(false)
		}
		overlay.CostTrackingSince = nil
		if *overlay.CostTrackingEnabled {
			overlay.CostTrackingSince = &now
			if global != nil && global.CostTrackingEnabled != nil && *global.CostTrackingEnabled && global.CostTrackingSince != nil {
				since := global.CostTrackingSince.UTC()
				overlay.CostTrackingSince = &since
			}
		}
		return &overlay, nil
	})
}

func (s *PricingStore) validateOverlay(overlay PricingUserOverlay) error {
	allowed := make(map[string]struct{}, len(s.catalog))
	for _, e := range s.catalog {
		allowed[e.ID] = struct{}{}
	}
	seen := map[string]bool{}
	enabledCount := 0
	for _, p := range overlay.Sources {
		if p.ID == "" {
			return fmt.Errorf("pricing source id is required")
		}
		if _, ok := allowed[p.ID]; !ok {
			return fmt.Errorf("%w id %q", ErrPricingUnknownSource, p.ID)
		}
		if seen[p.ID] {
			return fmt.Errorf("duplicate pricing source id %q", p.ID)
		}
		seen[p.ID] = true
		if p.Enabled {
			enabledCount++
		}
	}
	trackingEnabled := overlay.CostTrackingEnabled != nil && *overlay.CostTrackingEnabled
	if trackingEnabled && enabledCount == 0 {
		return ErrPricingNoSource
	}
	if enabledCount > 1 {
		return ErrPricingMultipleSources
	}
	return nil
}

func userPricingPath() (string, error) {
	dir, err := configdir.UserConfigDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "pricing.yaml"), nil
}
