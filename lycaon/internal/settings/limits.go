package settings

import (
	"fmt"

	"github.com/lycaon/lycaon/internal/llm"
	"github.com/lycaon/lycaon/internal/settingsfile"
	"github.com/lycaon/lycaon/internal/settingsoverlay"
)

// LimitsStore merges bundled session defaults with the device's and a project's limits.
type LimitsStore struct {
	file    settingsfile.File[SessionLimits]
	bundled SessionLimits
}

// NewLimitsStoreAt opens the device limits at globalPath.
func NewLimitsStoreAt(globalPath string) (*LimitsStore, error) {
	s := &LimitsStore{
		file:    settingsfile.File[SessionLimits]{Path: globalPath, Decode: settingsfile.Lenient[SessionLimits]},
		bundled: DefaultSessionLimits(),
	}
	return s, s.file.Check()
}

// NewLimitsStore opens the user's device limits.
func NewLimitsStore() (*LimitsStore, error) {
	globalPath, err := userLimitsPath()
	if err != nil {
		return nil, err
	}
	return NewLimitsStoreAt(globalPath)
}

// LimitsView is the limits of one scope as Settings shows them.
type LimitsView struct {
	// Limits leaves a project file that cannot be read out; Rejected names it.
	Limits     SessionLimits
	MergedFrom []string
	Rejected   []ProjectRejection
}

// View returns the limits of scope and the project content that did not apply.
func (s *LimitsStore) View(scope llm.SettingsScope, projectDir string) (LimitsView, error) {
	view, unread, err := s.view(scope, projectDir)
	if unread != nil {
		view.Rejected = rejections(unreadableProjectFile(settingsoverlay.BasenameLimits, unread))
	}
	return view, err
}

func (s *LimitsStore) view(scope llm.SettingsScope, projectDir string) (view LimitsView, unreadProject, err error) {
	device, err := s.file.Read()
	if err != nil {
		return LimitsView{}, nil, err
	}
	view = LimitsView{Limits: MergeSessionLimits(s.bundled, device.Value), MergedFrom: []string{"bundled"}}
	if device.Exists() {
		view.MergedFrom = append(view.MergedFrom, "global")
	}
	if scope != llm.SettingsScopeProject || projectDir == "" {
		return view, nil, nil
	}
	project, err := projectLimits(projectDir).Read()
	if err != nil {
		return view, err, nil
	}
	if project.Exists() {
		view.Limits = MergeSessionLimits(view.Limits, project.Value.layer)
		view.MergedFrom = append(view.MergedFrom, "project")
		view.Rejected = rejections(project.Value.rejection())
	}
	return view, nil, nil
}

// Get returns the limits in force. An error means a layer cannot be read, so
// no other layer may stand in for it.
func (s *LimitsStore) Get(scope llm.SettingsScope, projectDir string) (SessionLimits, error) {
	view, unread, err := s.view(scope, projectDir)
	if err == nil {
		err = unread
	}
	if err != nil {
		return SessionLimits{}, err
	}
	return view.Limits, nil
}

// ProjectLimitsAdapter serves resolved project limits.
type ProjectLimitsAdapter struct {
	Store *LimitsStore
}

// SessionLimits returns merged project-scoped limits.
func (a ProjectLimitsAdapter) SessionLimits(projectDir string) (SessionLimits, error) {
	if a.Store == nil {
		return DefaultSessionLimits(), nil
	}
	return a.Store.Get(llm.SettingsScopeProject, projectDir)
}

// UpdateGlobal changes the limits the person set for this device. A limit left
// unset follows the bundled default.
func (s *LimitsStore) UpdateGlobal(change func(*SessionLimits) error) error {
	_, err := s.file.Update(func(present settingsfile.Content[SessionLimits]) (*SessionLimits, error) {
		if err := change(&present.Value); err != nil {
			return nil, err
		}
		if present.Value == (SessionLimits{}) {
			return nil, nil
		}
		return &present.Value, nil
	})
	return err
}

// UpdateProject changes the limits a project holds itself.
func (s *LimitsStore) UpdateProject(projectDir string, change func(*SessionLimits) error) error {
	return updateProjectFile(projectLimits(projectDir), func(present *projectLimitsFile) (bool, error) {
		if len(present.ignored) > 0 {
			return false, ErrProjectSettingsNeedRepair
		}
		if err := change(&present.layer); err != nil {
			return false, err
		}
		present.layer = projectLayer(present.layer)
		return present.layer != (SessionLimits{}), nil
	})
}

func projectLimits(projectDir string) settingsfile.File[projectLimitsFile] {
	return projectFile(projectDir, settingsoverlay.BasenameLimits, decodeProjectLimits)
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
