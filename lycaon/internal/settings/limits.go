package settings

import (
	"errors"
	"fmt"
	"os"
	"sync"

	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/llm"
	"github.com/lycaon/lycaon/internal/settingsoverlay"
	"gopkg.in/yaml.v3"
)

// LimitsStore loads bundled session defaults and optional global/project overlays.
type LimitsStore struct {
	mu         sync.RWMutex
	globalPath string
	bundled    SessionLimits
	global     *SessionLimits
}

// NewLimitsStoreAt loads the global overlay at globalPath.
func NewLimitsStoreAt(globalPath string) (*LimitsStore, error) {
	s := &LimitsStore{
		globalPath: globalPath,
		bundled:    DefaultSessionLimits(),
	}
	if data, err := os.ReadFile(globalPath); err == nil {
		var lim SessionLimits
		if err := yaml.Unmarshal(data, &lim); err != nil {
			return nil, fmt.Errorf("parse global limits: %w", err)
		}
		lim = NormalizeSessionLimits(lim)
		s.global = &lim
	} else if !os.IsNotExist(err) {
		return nil, err
	}
	return s, nil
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
	file, ok, rejected := readProjectFile(projectDir, settingsoverlay.BasenameLimits, loadProjectLimitsFile)
	if ok {
		rejected = file.rejection()
	}
	return file, ok, rejected
}

// Get returns effective limits for scope.
func (s *LimitsStore) Get(scope llm.SettingsScope, projectDir string) SessionLimits {
	s.mu.RLock()
	lim := s.bundled
	if s.global != nil {
		lim = MergeSessionLimits(lim, *s.global)
	}
	s.mu.RUnlock()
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
	s.mu.RLock()
	layers := []string{"bundled"}
	if s.global != nil {
		layers = append(layers, "global")
	}
	s.mu.RUnlock()
	if scope == llm.SettingsScopeProject && projectDir != "" {
		if _, ok, _ := s.readProject(projectDir); ok {
			layers = append(layers, "project")
		}
	}
	return layers
}

// PutGlobal persists global user limits overlay.
func (s *LimitsStore) PutGlobal(lim SessionLimits) error {
	lim = NormalizeSessionLimits(lim)
	data, err := yaml.Marshal(lim)
	if err != nil {
		return err
	}
	if err := writeSettingsFile(s.globalPath, data); err != nil {
		return err
	}
	s.mu.Lock()
	n := lim
	s.global = &n
	s.mu.Unlock()
	return nil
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
