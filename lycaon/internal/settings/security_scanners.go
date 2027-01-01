package settings

import (
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"github.com/lycaon/lycaon/config"

	"github.com/lycaon/lycaon/internal/configdir"
	"github.com/lycaon/lycaon/internal/settingsoverlay"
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
	bundled SecurityScannersConfig
	global  *settingsoverlay.DeviceFile[SecurityScannersUserOverlay]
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

// NewSecurityScannersStoreAt loads the overlay at globalPath.
func NewSecurityScannersStoreAt(globalPath string) (*SecurityScannersStore, error) {
	s := &SecurityScannersStore{}
	if err := s.reloadBundled(); err != nil {
		return nil, err
	}
	var err error
	s.global, err = settingsoverlay.OpenDeviceFile(globalPath, func(data []byte) (SecurityScannersUserOverlay, error) {
		var overlay SecurityScannersUserOverlay
		if err := config.DecodeYAML(data, &overlay); err != nil {
			return overlay, fmt.Errorf("parse global Security scanners: %w", err)
		}
		return overlay, nil
	})
	if err != nil {
		return nil, err
	}
	return s, nil
}

func (s *SecurityScannersStore) reloadBundled() error {
	cfg, err := bundledSecurityScanners()
	if err != nil {
		return err
	}
	s.bundled = cfg
	return nil
}

// Effective returns merged Security scanners settings for API and runtime.
func (s *SecurityScannersStore) Effective() SecurityScannersConfig {
	enabled := s.bundled.Enabled
	overlay := s.global.Load()
	if overlay != nil && overlay.Enabled != nil {
		enabled = *overlay.Enabled
	}
	return SecurityScannersConfig{
		Enabled:           enabled,
		LandedChangeScope: effectiveLandedChangeScope(overlay),
		SourceVerify:      effectiveSourceVerify(overlay),
	}
}

// ParseLandedChangeScope admits only a declared landed-change scope, trimmed.
func ParseLandedChangeScope(raw string) (wire.LandedChangeScope, bool) {
	scope := wire.LandedChangeScope(strings.TrimSpace(raw))
	return scope, slices.Contains(wire.AllLandedChangeScopeValues(), scope)
}

// effectiveLandedChangeScope is the overlay's declared scope, else path_scoped,
// the narrower scan that is also the bundled default.
func effectiveLandedChangeScope(overlay *SecurityScannersUserOverlay) wire.LandedChangeScope {
	if overlay != nil && overlay.LandedChangeScope != nil {
		if scope, ok := ParseLandedChangeScope(*overlay.LandedChangeScope); ok {
			return scope
		}
	}
	return wire.LandedChangeScopePathScoped
}

func effectiveSourceVerify(overlay *SecurityScannersUserOverlay) string {
	if overlay != nil && overlay.SourceVerify != nil {
		if strings.TrimSpace(*overlay.SourceVerify) == SourceVerifyContent {
			return SourceVerifyContent
		}
	}
	return SourceVerifyStat
}

// MergedFrom reports which layers contributed.
func (s *SecurityScannersStore) MergedFrom() []string {
	layers := []string{"bundled"}
	if s.global.Load() != nil {
		layers = append(layers, "global")
	}
	return layers
}

// PutGlobal persists the user overlay.
func (s *SecurityScannersStore) PutGlobal(overlay SecurityScannersUserOverlay) error {
	return s.UpdateGlobal(func(current *SecurityScannersUserOverlay) { *current = overlay })
}

// UpdateGlobal saves what change makes of the present user overlay. It may run
// again when another program saves the overlay meanwhile.
func (s *SecurityScannersStore) UpdateGlobal(change func(overlay *SecurityScannersUserOverlay)) error {
	err := s.global.Update(func(current *SecurityScannersUserOverlay) (*SecurityScannersUserOverlay, error) {
		var next SecurityScannersUserOverlay
		if current != nil {
			next = *current
		}
		change(&next)
		return &next, nil
	})
	if err != nil {
		return err
	}
	s.mu.Lock()
	if s.changed != nil {
		close(s.changed)
	}
	s.changed = make(chan struct{})
	s.mu.Unlock()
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

func (s *SecurityScannersStore) OverlayLandedChangeScope() (wire.LandedChangeScope, bool) {
	if s == nil {
		return "", false
	}
	overlay := s.global.Load()
	if overlay == nil || overlay.LandedChangeScope == nil {
		return "", false
	}
	scope, ok := ParseLandedChangeScope(*overlay.LandedChangeScope)
	if !ok {
		return "", false
	}
	return scope, true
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

func boolPtr(v bool) *bool { return &v }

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
