package settings

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/lycaon/lycaon/config"
	"github.com/lycaon/lycaon/internal/configdir"
	"github.com/lycaon/lycaon/internal/llm"
	"github.com/lycaon/lycaon/internal/settingsfile"
	"github.com/lycaon/lycaon/internal/settingsoverlay"
	"github.com/lycaon/lycaon/pkg/pathglob"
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
	file    settingsfile.File[ReviewConfig]
	bundled ReviewConfig
}

// NewReviewStoreAt opens the global overlay at globalPath.
func NewReviewStoreAt(globalPath string) (*ReviewStore, error) {
	bundled, err := bundledReviewConfig()
	if err != nil && !os.IsNotExist(err) {
		return nil, err
	}
	s := &ReviewStore{
		file:    settingsfile.File[ReviewConfig]{Path: globalPath, Decode: decodeReview},
		bundled: normalizeReviewConfig(bundled),
	}
	return s, s.file.Check()
}

// NewReviewStore loads bundled review defaults and optional global overlay.
func NewReviewStore() (*ReviewStore, error) {
	globalPath, err := userReviewPath()
	if err != nil {
		return nil, err
	}
	return NewReviewStoreAt(globalPath)
}

func decodeReview(data []byte) (ReviewConfig, error) {
	cfg, err := settingsfile.Strict[ReviewConfig](data)
	return normalizeReviewConfig(cfg), err
}

func projectReview(projectDir string) settingsfile.File[ReviewConfig] {
	return projectFile(projectDir, settingsoverlay.BasenameReview, decodeReview)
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

// PathsVersion names the rules of one layer, which a save replaces whole.
func (cfg ReviewConfig) PathsVersion() (settingsfile.Version, error) {
	return settingsfile.VersionOf(cfg.ReviewPaths)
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

// ReviewLayers separates the rules a scope holds itself from those it inherits.
type ReviewLayers struct {
	Own       ReviewConfig
	Inherited []InheritedReviewRule
	// Contributed names the layers that hold a file.
	Contributed []string
	// Rejected reports a project file the host could not read.
	Rejected []ProjectRejection
	// Unread is why the device file cannot be read.
	Unread error
}

func (l ReviewLayers) effective() ReviewConfig {
	rules := make([]ContentReviewRule, 0, len(l.Inherited)+len(l.Own.ReviewPaths))
	for _, inherited := range l.Inherited {
		rules = append(rules, inherited.Rule)
	}
	return ReviewConfig{ReviewPaths: append(rules, l.Own.ReviewPaths...)}
}

// Get returns effective review config for scope.
func (s *ReviewStore) Get(scope llm.SettingsScope, projectDir string) ReviewConfig {
	return s.Layers(scope, projectDir).effective()
}

// Layers returns the rules of scope, split by where they are held. The paths a
// file protects are unknown while it cannot be read, so every edit then asks.
func (s *ReviewStore) Layers(scope llm.SettingsScope, projectDir string) ReviewLayers {
	layers := ReviewLayers{Contributed: []string{"bundled"}}
	for _, rule := range s.bundled.ReviewPaths {
		layers.Inherited = append(layers.Inherited, InheritedReviewRule{Rule: rule, Origin: ReviewOriginBundled})
	}
	device, err := s.file.Read()
	if err != nil {
		layers.Unread = err
		device.Value = reviewEverything("the review settings can be read (" + err.Error() + ")")
	} else if device.Exists() {
		layers.Contributed = append(layers.Contributed, "global")
	}
	if scope != llm.SettingsScopeProject || projectDir == "" {
		layers.Own = device.Value
		return layers
	}
	for _, rule := range device.Value.ReviewPaths {
		layers.Inherited = append(layers.Inherited, InheritedReviewRule{Rule: rule, Origin: ReviewOriginGlobal, File: s.file.Path})
	}
	project, err := projectReview(projectDir).Read()
	if rejected := unreadableProjectFile(settingsoverlay.BasenameReview, err); rejected != nil {
		layers.Rejected = rejections(rejected)
		project.Value = reviewEverything("this project's review settings can be read (" + rejected.Detail + ")")
	} else if project.Exists() {
		layers.Contributed = append(layers.Contributed, "project")
	}
	layers.Own = project.Value
	return layers
}

func reviewEverything(until string) ReviewConfig {
	return ReviewConfig{ReviewPaths: []ContentReviewRule{{Path: "**", Reason: "Every edit asks for review until " + until + "."}}}
}

// UpdateGlobal changes the device's own review rules.
func (s *ReviewStore) UpdateGlobal(change func(*ReviewConfig) error) error {
	_, err := s.file.Update(func(present settingsfile.Content[ReviewConfig]) (*ReviewConfig, error) {
		if err := change(&present.Value); err != nil {
			return nil, err
		}
		next := normalizeReviewConfig(present.Value)
		return &next, nil
	})
	return err
}

// UpdateProject changes a project's own review rules.
func (s *ReviewStore) UpdateProject(projectDir string, change func(*ReviewConfig) error) error {
	return updateProjectFile(projectReview(projectDir), func(present *ReviewConfig) (bool, error) {
		err := change(present)
		*present = normalizeReviewConfig(*present)
		return true, err
	})
}

// MatchesReviewPath reports whether tool/path requires human edit review.
// A rule paused by DisabledUntil is inert until that instant passes.
func (cfg ReviewConfig) MatchesReviewPath(tool, path string) bool {
	now := time.Now()
	for _, r := range cfg.ReviewPaths {
		if r.Tool != "" && r.Tool != tool {
			continue
		}
		if r.DisabledUntil != nil && r.DisabledUntil.After(now) {
			continue
		}
		if reviewPathCovers(r.Path, path) {
			return true
		}
	}
	return false
}

// reviewPathCovers reports whether a review rule's path glob covers path. A bare
// `*` or `**` names the whole tree; everything else is repo-relative coverage,
// where a plain directory names its descendants. An empty pattern cannot arrive
// here — normalizeReviewConfig drops a rule that names no path.
func reviewPathCovers(pattern, path string) bool {
	pattern = strings.TrimSpace(pattern)
	if pattern == "*" || pattern == "**" {
		return true
	}
	return pathglob.Covers(pattern, path)
}

func userReviewPath() (string, error) {
	dir, err := configdir.UserConfigDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, settingsoverlay.BasenameReview), nil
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
