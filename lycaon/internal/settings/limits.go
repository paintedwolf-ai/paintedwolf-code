package settings

import (
	"errors"
	"fmt"
	"os"

	"gopkg.in/yaml.v3"

	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/llm"
	"github.com/lycaon/lycaon/internal/settingsoverlay"
)

// LimitsStore loads bundled session defaults and optional global/project overlays.
type LimitsStore struct {
	bundled SessionLimits
	global  *settingsoverlay.DeviceFile[SessionLimits]
}

// NewLimitsStoreAt loads the global overlay at globalPath.
func NewLimitsStoreAt(globalPath string) (*LimitsStore, error) {
	global, err := settingsoverlay.OpenDeviceFile(globalPath, func(data []byte) (SessionLimits, error) {
		var lim SessionLimits
		if err := yaml.Unmarshal(data, &lim); err != nil {
			return lim, fmt.Errorf("parse global limits: %w", err)
		}
		return NormalizeSessionLimits(lim), nil
	})
	if err != nil {
		return nil, err
	}
	return &LimitsStore{bundled: DefaultSessionLimits(), global: global}, nil
}

// NewLimitsStore loads bundled session.yaml defaults and optional global overlay.
func NewLimitsStore() (*LimitsStore, error) {
	globalPath, err := userLimitsPath()
	if err != nil {
		return nil, err
	}
	return NewLimitsStoreAt(globalPath)
}

func (s *LimitsStore) readProject(projectDir string) (projectLimitsFile, bool, *ProjectRejection) {
	if projectDir == "" {
		return projectLimitsFile{}, false, nil
	}
	file, ok, rejected := readProjectFile(projectDir, settingsoverlay.BasenameLimits, decodeProjectLimits)
	if ok {
		rejected = file.rejection()
	}
	return file, ok, rejected
}

func (s *LimitsStore) device(global *SessionLimits) SessionLimits {
	if global == nil {
		return s.bundled
	}
	return MergeSessionLimits(s.bundled, *global)
}

// Get returns effective limits for scope.
func (s *LimitsStore) Get(scope llm.SettingsScope, projectDir string) SessionLimits {
	lim := s.device(s.global.Load())
	if scope == llm.SettingsScopeProject && projectDir != "" {
		if file, ok, _ := s.readProject(projectDir); ok {
			lim = MergeSessionLimits(lim, file.layer)
		}
	}
	return lim
}

// ProjectRejected reports project limits.yaml content the host did not apply:
// an unreadable file, for which the device's limits stand in, or device-only
// keys ignored beside the file's spend guardrail.
func (s *LimitsStore) ProjectRejected(projectDir string) []ProjectRejection {
	_, _, rejected := s.readProject(projectDir)
	return rejections(rejected)
}

// ProjectLimitsAdapter serves resolved project limits.
type ProjectLimitsAdapter struct {
	Store *LimitsStore
}

// SessionLimits returns merged project-scoped limits.
func (a ProjectLimitsAdapter) SessionLimits(projectDir string) SessionLimits {
	if a.Store == nil {
		return DefaultSessionLimits()
	}
	return a.Store.Get(llm.SettingsScopeProject, projectDir)
}

// MergedFrom reports which layers contributed.
func (s *LimitsStore) MergedFrom(scope llm.SettingsScope, projectDir string) []string {
	layers := []string{"bundled"}
	if s.global.Load() != nil {
		layers = append(layers, "global")
	}
	if scope == llm.SettingsScopeProject && projectDir != "" {
		if _, ok, _ := s.readProject(projectDir); ok {
			layers = append(layers, "project")
		}
	}
	return layers
}

// PutGlobal persists global user limits overlay.
func (s *LimitsStore) PutGlobal(lim SessionLimits) error {
	return s.UpdateGlobal(func(SessionLimits) SessionLimits { return lim })
}

// UpdateGlobal saves what change makes of the device's present limits. It may
// run again when another program saves them meanwhile.
func (s *LimitsStore) UpdateGlobal(change func(current SessionLimits) SessionLimits) error {
	return s.global.Update(func(global *SessionLimits) (*SessionLimits, error) {
		lim := NormalizeSessionLimits(change(s.device(global)))
		return &lim, nil
	})
}

// PutProject persists the limits a project may hold at <overlay>/limits.yaml.
func (s *LimitsStore) PutProject(projectDir string, lim SessionLimits) error {
	if len(s.ProjectRejected(projectDir)) > 0 {
		return ErrProjectSettingsNeedRepair
	}
	lim = projectLayer(lim)
	path := projectLimitsPath(projectDir)
	if lim == (SessionLimits{}) {
		if _, err := fseffect.Remove(fseffect.RemoveRequest{Kind: fseffect.RemoveFile, Location: fseffect.PathLocation(path)}); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		return nil
	}
	data, err := yaml.Marshal(lim)
	if err != nil {
		return err
	}
	return writeSettingsFile(path, data)
}

// Service bundles approval and limits stores for HTTP handlers.
type Service struct {
	Approvals        *ApprovalStore
	Limits           *LimitsStore
	Review           *ReviewStore
	FileSummaries    *FileSummariesStore
	Power            *PowerStore
	SecurityScanners *SecurityScannersStore
	Pricing          *PricingStore
	TrustSurfaces    *TrustSurfacesStore
	Verify           *VerifyStore
}

// NewService loads device settings.
func NewService() (*Service, error) {
	perms, err := NewApprovalStore()
	if err != nil {
		return nil, fmt.Errorf("approvals: %w", err)
	}
	limits, err := NewLimitsStore()
	if err != nil {
		return nil, fmt.Errorf("limits: %w", err)
	}
	review, err := NewReviewStore()
	if err != nil {
		return nil, fmt.Errorf("review: %w", err)
	}
	fileSummaries, err := NewFileSummariesStore()
	if err != nil {
		return nil, fmt.Errorf("file summaries: %w", err)
	}
	power, err := NewPowerStore()
	if err != nil {
		return nil, fmt.Errorf("power: %w", err)
	}
	security, err := NewSecurityScannersStore()
	if err != nil {
		return nil, fmt.Errorf("security scans: %w", err)
	}
	pricingStore, err := NewPricingStore()
	if err != nil {
		return nil, fmt.Errorf("pricing: %w", err)
	}
	trustSurfaces, err := NewTrustSurfacesStore()
	if err != nil {
		return nil, fmt.Errorf("trust surfaces: %w", err)
	}
	verify, err := NewVerifyStore()
	if err != nil {
		return nil, fmt.Errorf("verify: %w", err)
	}
	return &Service{
		Approvals:        perms,
		Limits:           limits,
		Review:           review,
		FileSummaries:    fileSummaries,
		Power:            power,
		SecurityScanners: security,
		Pricing:          pricingStore,
		TrustSurfaces:    trustSurfaces,
		Verify:           verify,
	}, nil
}
