package settings

import (
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"sync"
	"time"

	"github.com/lycaon/lycaon/internal/configdir"
	"github.com/lycaon/lycaon/internal/pricing"
	"github.com/lycaon/lycaon/internal/settingsfile"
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
	file    settingsfile.File[PricingUserOverlay]
	catalog []pricing.SourceConfig

	mu  sync.RWMutex
	now func() time.Time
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
	store := &PricingStore{
		catalog: append([]pricing.SourceConfig(nil), cfg.Sources...),
		now:     func() time.Time { return time.Now().UTC() },
	}
	store.file = settingsfile.File[PricingUserOverlay]{Path: globalPath, Decode: store.decode}
	return store, store.file.Check()
}

func (s *PricingStore) decode(data []byte) (PricingUserOverlay, error) {
	overlay, err := settingsfile.Lenient[PricingUserOverlay](data)
	if err != nil {
		return overlay, err
	}
	return overlay, s.validateOverlay(overlay)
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
	return append([]pricing.SourceConfig(nil), s.catalog...)
}

// Effective returns the pricing the runtime applies. While the file cannot be
// read, costs are tracked and no source is taken, so they show as unpriced.
func (s *PricingStore) Effective() PricingEffective {
	eff, err := s.Read()
	if err != nil {
		return PricingEffective{CostTrackingEnabled: true}
	}
	return eff
}

// Read returns merged pricing settings, or why the file cannot be read. What
// the person did not set follows the default: tracking on, first catalog source.
func (s *PricingStore) Read() (PricingEffective, error) {
	present, err := s.file.Read()
	if err != nil {
		return PricingEffective{}, err
	}
	return s.effective(present.Value), nil
}

func (s *PricingStore) effective(overlay PricingUserOverlay) PricingEffective {
	eff := PricingEffective{
		CostTrackingEnabled: overlay.CostTrackingEnabled == nil || *overlay.CostTrackingEnabled,
		Sources:             make([]PricingSourcePref, 0, len(s.catalog)),
	}
	if overlay.CostTrackingSince != nil && eff.CostTrackingEnabled {
		since := overlay.CostTrackingSince.UTC()
		eff.CostTrackingSince = &since
	}
	for i, source := range s.catalog {
		enabled := overlay.Sources == nil && i == 0
		for _, pref := range overlay.Sources {
			enabled = enabled || pref.ID == source.ID && pref.Enabled
		}
		eff.Sources = append(eff.Sources, PricingSourcePref{ID: source.ID, Enabled: enabled})
	}
	return eff
}

// UpdateGlobal changes the overlay and stamps when the person turned tracking on.
func (s *PricingStore) UpdateGlobal(change func(*PricingUserOverlay) error) error {
	s.mu.RLock()
	now := s.now
	s.mu.RUnlock()
	_, err := s.file.Update(func(present settingsfile.Content[PricingUserOverlay]) (*PricingUserOverlay, error) {
		overlay := present.Value
		since, wasOn := overlay.CostTrackingSince, overlay.CostTrackingEnabled != nil && *overlay.CostTrackingEnabled
		if err := change(&overlay); err != nil {
			return nil, err
		}
		if err := s.validateOverlay(overlay); err != nil {
			return nil, err
		}
		if eff := s.effective(overlay); eff.CostTrackingEnabled && !slices.ContainsFunc(eff.Sources, func(p PricingSourcePref) bool { return p.Enabled }) {
			return nil, ErrPricingNoSource
		}
		overlay.CostTrackingSince = nil
		if overlay.CostTrackingEnabled != nil && *overlay.CostTrackingEnabled {
			if !wasOn || since == nil {
				stamp := now().UTC()
				since = &stamp
			}
			overlay.CostTrackingSince = since
		}
		return &overlay, nil
	})
	return err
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
	if trackingEnabled && overlay.Sources != nil && enabledCount == 0 {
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
