package settings

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/lycaon/lycaon/config"
	"github.com/lycaon/lycaon/internal/configdir"
	"github.com/lycaon/lycaon/internal/llm"
	"github.com/lycaon/lycaon/internal/settingsoverlay"
	"github.com/lycaon/lycaon/internal/toolcontract"
)

// ContentReviewRule matches edits by path and optional tool.
// DisabledUntil pauses this rule until the specified time.
type ContentReviewRule struct {
	Tool          string     `yaml:"tool,omitempty" json:"tool,omitempty"`
	Path          string     `yaml:"path" json:"path"`
	Reason        string     `yaml:"reason,omitempty" json:"reason,omitempty"`
	DisabledUntil *time.Time `yaml:"disabled_until,omitempty" json:"disabled_until,omitempty"`
}

// ReviewConfig selects edits that require content review within a scope.
type ReviewConfig struct {
	ReviewPaths []ContentReviewRule `yaml:"review_paths" json:"review_paths"`
}

// ReviewStore loads bundled, global, and project review overlays.
type ReviewStore struct {
	mu         sync.RWMutex
	globalPath string
	bundled    ReviewConfig
}

// NewReviewStoreAt loads the global overlay at globalPath.
func NewReviewStoreAt(globalPath string) (*ReviewStore, error) {
	s := &ReviewStore{
		globalPath: globalPath,
	}
	if err := s.reloadBundled(); err != nil {
		return nil, err
	}
	if _, err := loadReviewFile(globalPath); err != nil && !os.IsNotExist(err) {
		return nil, err
	}
	return s, nil
}

// NewReviewStore loads bundled review defaults and optional global overlay.
func NewReviewStore() (*ReviewStore, error) {
	globalPath, err := userReviewPath()
	if err != nil {
		return nil, err
	}
	return NewReviewStoreAt(globalPath)
}

func (s *ReviewStore) reloadBundled() error {
	cfg, err := bundledReviewConfig()
	if err != nil {
		if os.IsNotExist(err) {
			s.bundled = ReviewConfig{}
			return nil
		}
		return err
	}
	s.bundled = normalizeReviewConfig(cfg)
	return nil
}

func loadReviewFile(path string) (ReviewConfig, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return ReviewConfig{}, err
	}
	return decodeReview(data)
}

func decodeReview(data []byte) (ReviewConfig, error) {
	var cfg ReviewConfig
	if err := decodeProjectFile(data, &cfg); err != nil {
		return ReviewConfig{}, err
	}
	return normalizeReviewConfig(cfg), nil
}

func normalizeReviewConfig(cfg ReviewConfig) ReviewConfig {
	out := make([]ContentReviewRule, 0, len(cfg.ReviewPaths))
	for _, r := range cfg.ReviewPaths {
		r.Tool = strings.TrimSpace(r.Tool)
		r.Path = strings.TrimSpace(r.Path)
		if r.Path == "" {
			continue // a review rule must name a path glob
		}
		out = append(out, r)
	}
	cfg.ReviewPaths = out
	return cfg
}

// ReviewOrigin names the settings layer that holds a rule.
type ReviewOrigin string

const (
	ReviewOriginBundled ReviewOrigin = "bundled"
	ReviewOriginGlobal  ReviewOrigin = "global"
)

// InheritedReviewRule is a rule of a layer below the one being read.
type InheritedReviewRule struct {
	Rule   ContentReviewRule
	Origin ReviewOrigin
	// File holds a global rule; bundled rules have none.
	File string
}

// Get applies all layers. An unreadable device file cannot silently remove its rules.
func (s *ReviewStore) Get(scope llm.SettingsScope, projectDir string) ReviewConfig {
	s.mu.RLock()
	defer s.mu.RUnlock()
	snap, err := s.layersLocked(scope, projectDir)
	if err != nil {
		return ReviewConfig{ReviewPaths: []ContentReviewRule{{Path: "**", Reason: "Every edit asks for review until the device review settings can be read."}}}
	}
	return snap.Effective
}

func (s *ReviewStore) readProject(projectDir string) (ReviewConfig, bool, *ProjectRejection) {
	if projectDir == "" {
		return ReviewConfig{}, false, nil
	}
	return readProjectFile(projectDir, settingsoverlay.BasenameReview, decodeReview)
}

// reviewEverythingRule stands in for a project review.yaml the host could not
// read: the paths it protected are unknown, so every edit asks for review.
// reviewRuleAppliesToTool reports whether the rule is about tool. One without a
// tool is about every tool.
func reviewRuleAppliesToTool(rule ContentReviewRule, tool string) bool {
	ruleTool := strings.TrimSpace(rule.Tool)
	return ruleTool == "" || toolcontract.ReviewNameCovers(ruleTool, tool)
}

func reviewEverythingRule(rejected ProjectRejection) ContentReviewRule {
	return ContentReviewRule{Path: "**", Reason: "Every edit asks for review until this project's review settings can be read (" + rejected.Detail + ")."}
}

// ProjectRejected reports a project review.yaml the host could not apply.
func (s *ReviewStore) ProjectRejected(projectDir string) []ProjectRejection {
	_, _, rejected := s.readProject(projectDir)
	return rejections(rejected)
}

func (s *ReviewStore) PutGlobal(cfg ReviewConfig) error {
	_, err := s.PutScoped(llm.SettingsScopeGlobal, "", cfg, "")
	return err
}

func (s *ReviewStore) PutProject(projectDir string, cfg ReviewConfig) error {
	_, err := s.PutScoped(llm.SettingsScopeProject, projectDir, cfg, "")
	return err
}

// MatchesReviewPath reports whether a change by tool to path, in the folder
// root, requires human edit review. A rule paused by DisabledUntil is inert
// until that instant passes.
func (cfg ReviewConfig) MatchesReviewPath(tool, root, path string) bool {
	now := time.Now()
	for _, r := range cfg.ReviewPaths {
		if !reviewRuleAppliesToTool(r, tool) {
			continue
		}
		if r.DisabledUntil != nil && r.DisabledUntil.After(now) {
			continue
		}
		if patternCoversFile(root, r.Path, path) {
			return true
		}
	}
	return false
}

func userReviewPath() (string, error) {
	dir, err := configdir.UserConfigDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, settingsoverlay.BasenameReview), nil
}

func projectReviewPath(projectDir string) string {
	return settingsoverlay.ProjectOverlayPath(projectDir, settingsoverlay.BasenameReview)
}

// bundledReviewConfig reads the embedded defaults.
func bundledReviewConfig() (ReviewConfig, error) {
	data, err := config.Read(config.Review)
	if err != nil {
		return ReviewConfig{}, err
	}
	var cfg ReviewConfig
	if err := config.DecodeYAML(data, &cfg); err != nil {
		return ReviewConfig{}, fmt.Errorf("parse bundled config: %w", err)
	}
	return cfg, nil
}
