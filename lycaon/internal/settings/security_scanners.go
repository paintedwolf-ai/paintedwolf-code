package settings

import (
	"fmt"
	"github.com/lycaon/lycaon/config"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"github.com/lycaon/lycaon/internal/configdir"
	"github.com/lycaon/lycaon/internal/settingsfile"
	wire "github.com/lycaon/lycaon/pkg/api"
)

// ProductLabel is the user-visible Settings / Context name for this capability.
const ProductLabel = "Security scanners"

// SecurityScannersOffDetail returns the shared disabled detail.
func SecurityScannersOffDetail() string {
	return ProductLabel + " is off — turn it on in Settings → " + ProductLabel
}

// SourceVerifyStat reuses hashes while file metadata matches.
const SourceVerifyStat = "stat"

// SourceVerifyContent re-reads every admitted file.
const SourceVerifyContent = "content"

// SecurityScannersConfig is the on-disk security-scanners.yaml shape.
type SecurityScannersConfig struct {
	Enabled           bool                   `yaml:"enabled"`
	LandedChangeScope wire.LandedChangeScope `yaml:"-"`
	SourceVerify      string                 `yaml:"-"`
}

// SecurityScannersStore loads bundled defaults and optional global user overlay.
type SecurityScannersStore struct {
	file    settingsfile.File[SecurityScannersUserOverlay]
	bundled SecurityScannersConfig

	mu      sync.Mutex
	changed chan struct{}
}

// SecurityScannersUserOverlay is persisted at ~/.config/paintedwolf/security-scanners.yaml.
type SecurityScannersUserOverlay struct {
	Enabled           *bool   `yaml:"enabled,omitempty"`
	LandedChangeScope *string `yaml:"landed_change_scope,omitempty"`
	SourceVerify      *string `yaml:"source_verify,omitempty"`
}

// NewSecurityScannersStore loads Security scanner settings.
func NewSecurityScannersStore() (*SecurityScannersStore, error) {
	globalPath, err := userSecurityScannersPath()
	if err != nil {
		return nil, err
	}
	return NewSecurityScannersStoreAt(globalPath)
}

// NewSecurityScannersStoreAt opens the overlay at globalPath.
func NewSecurityScannersStoreAt(globalPath string) (*SecurityScannersStore, error) {
	bundled, err := bundledSecurityScanners()
	if err != nil {
		return nil, err
	}
	s := &SecurityScannersStore{
		file: settingsfile.File[SecurityScannersUserOverlay]{
			Path: globalPath, Decode: settingsfile.Strict[SecurityScannersUserOverlay],
		},
		bundled: bundled,
	}
	return s, s.file.Check()
}

// Effective returns the settings the runtime applies. While the file cannot be
// read, scanning stays on: a switch nobody can read is not switched off.
func (s *SecurityScannersStore) Effective() SecurityScannersConfig {
	cfg, err := s.Read()
	if err != nil {
		cfg.Enabled = true
	}
	return cfg
}

// Read returns the merged settings, or why the file cannot be read.
func (s *SecurityScannersStore) Read() (SecurityScannersConfig, error) {
	present, err := s.file.Read()
	overlay := present.Value
	enabled := s.bundled.Enabled
	if overlay.Enabled != nil {
		enabled = *overlay.Enabled
	}
	return SecurityScannersConfig{
		Enabled:           enabled,
		LandedChangeScope: effectiveLandedChangeScope(overlay),
		SourceVerify:      effectiveSourceVerify(overlay),
	}, err
}

// ParseLandedChangeScope admits only a declared landed-change scope, trimmed.
func ParseLandedChangeScope(raw string) (wire.LandedChangeScope, bool) {
	scope := wire.LandedChangeScope(strings.TrimSpace(raw))
	return scope, slices.Contains(wire.AllLandedChangeScopeValues(), scope)
}

// effectiveLandedChangeScope is the overlay's declared scope, else path_scoped,
// the narrower scan that is also the bundled default.
func effectiveLandedChangeScope(overlay SecurityScannersUserOverlay) wire.LandedChangeScope {
	if overlay.LandedChangeScope != nil {
		if scope, ok := ParseLandedChangeScope(*overlay.LandedChangeScope); ok {
			return scope
		}
	}
	return wire.LandedChangeScopePathScoped
}

func effectiveSourceVerify(overlay SecurityScannersUserOverlay) string {
	if overlay.SourceVerify != nil {
		if strings.TrimSpace(*overlay.SourceVerify) == SourceVerifyContent {
			return SourceVerifyContent
		}
	}
	return SourceVerifyStat
}

// MergedFrom reports which layers contributed.
func (s *SecurityScannersStore) MergedFrom() []string {
	layers := []string{"bundled"}
	if present, err := s.file.Read(); err == nil && present.Exists() {
		layers = append(layers, "global")
	}
	return layers
}

// UpdateGlobal changes the user overlay.
func (s *SecurityScannersStore) UpdateGlobal(change func(*SecurityScannersUserOverlay) error) error {
	_, err := s.file.Update(func(present settingsfile.Content[SecurityScannersUserOverlay]) (*SecurityScannersUserOverlay, error) {
		if err := change(&present.Value); err != nil {
			return nil, err
		}
		return &present.Value, nil
	})
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.changed != nil {
		close(s.changed)
	}
	s.changed = make(chan struct{})
	return nil
}

// Changed closes after a successful settings write. Subscribe before reading
// Effective so a concurrent update cannot be lost between the read and wait.
func (s *SecurityScannersStore) Changed() <-chan struct{} {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.changed == nil {
		s.changed = make(chan struct{})
	}
	return s.changed
}

// OverlayLandedChangeScope returns the scope the person chose, if any.
func (s *SecurityScannersStore) OverlayLandedChangeScope() (wire.LandedChangeScope, bool) {
	if s == nil {
		return "", false
	}
	present, err := s.file.Read()
	if err != nil || present.Value.LandedChangeScope == nil {
		return "", false
	}
	return ParseLandedChangeScope(*present.Value.LandedChangeScope)
}

func ValidateLandedChangeScope(scope string) string {
	if _, ok := ParseLandedChangeScope(scope); ok {
		return ""
	}
	values := make([]string, 0, len(wire.AllLandedChangeScopeValues()))
	for _, value := range wire.AllLandedChangeScopeValues() {
		values = append(values, string(value))
	}
	return "landed_change_scope must be " + strings.Join(values, " or ")
}

func ValidateSourceVerify(verify string) string {
	switch strings.TrimSpace(verify) {
	case SourceVerifyStat, SourceVerifyContent:
		return ""
	default:
		return "source_verify must be stat or content"
	}
}

func userSecurityScannersPath() (string, error) {
	dir, err := configdir.UserConfigDir()
	if err != nil {
		return "", err
	}
	// This overlay has device scope.
	return filepath.Join(dir, "security-scanners.yaml"), nil
}

// bundledSecurityScanners reads the embedded defaults.
func bundledSecurityScanners() (SecurityScannersConfig, error) {
	data, err := config.Read(config.SecurityScanners)
	if err != nil {
		return SecurityScannersConfig{}, err
	}
	var cfg SecurityScannersConfig
	if err := config.DecodeYAML(data, &cfg); err != nil {
		return SecurityScannersConfig{}, fmt.Errorf("parse bundled config: %w", err)
	}
	return cfg, nil
}
