package settings

import (
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/llm"
	"github.com/lycaon/lycaon/internal/settingsoverlay"
	"github.com/lycaon/lycaon/pkg/pathglob"
	"gopkg.in/yaml.v3"
)

// ReviewPathSkipMode selects whether a single-path review skip pauses the
// exact-path rule for 24 hours or removes it permanently.
type ReviewPathSkipMode string

const (
	ReviewPathSkipModeDay    ReviewPathSkipMode = "day"
	ReviewPathSkipModeAlways ReviewPathSkipMode = "always"
)

var (
	// ErrReviewPathSkipInvalid reports an empty, escaping, absolute, or
	// metacharacter-bearing path or unsupported skip mode.
	ErrReviewPathSkipInvalid = errors.New("invalid review path skip request")
	// ErrReviewPathSkipUnsafe reports that skipping one path cannot be
	// represented safely without weakening a broader, inherited, or
	// multi-tool review rule.
	ErrReviewPathSkipUnsafe = errors.New("path-only review skip cannot be represented without weakening broader review rules")
)

const reviewGlobMetacharacters = "*?[]\\"

func hasReviewGlobMetacharacters(value string) bool {
	return strings.ContainsAny(value, reviewGlobMetacharacters)
}

func validateSkipTargetPath(rawPath string) (string, error) {
	trimmed := strings.TrimSpace(rawPath)
	if trimmed == "" {
		return "", fmt.Errorf("%w: path is required", ErrReviewPathSkipInvalid)
	}
	if hasReviewGlobMetacharacters(trimmed) {
		return "", fmt.Errorf("%w: path contains glob metacharacters", ErrReviewPathSkipInvalid)
	}
	if filepath.IsAbs(trimmed) || strings.HasPrefix(trimmed, "/") {
		return "", fmt.Errorf("%w: path must be repo-relative", ErrReviewPathSkipInvalid)
	}
	norm := pathglob.NormalizeRel(trimmed)
	if norm == "" || norm == "." || norm == ".." || strings.HasPrefix(norm, "../") {
		return "", fmt.Errorf("%w: path escapes repository root", ErrReviewPathSkipInvalid)
	}
	return norm, nil
}

func reviewRuleAppliesToTool(rule ContentReviewRule, tool string) bool {
	ruleTool := strings.TrimSpace(rule.Tool)
	return ruleTool == "" || ruleTool == tool
}

func reviewRuleIsActive(rule ContentReviewRule, now time.Time) bool {
	return rule.DisabledUntil == nil || !rule.DisabledUntil.After(now)
}

func reviewRuleIsExactForTarget(rule ContentReviewRule, tool, normalizedTarget string) bool {
	if strings.TrimSpace(rule.Tool) != tool {
		return false
	}
	rawPattern := strings.TrimSpace(rule.Path)
	if rawPattern == "" || hasReviewGlobMetacharacters(rawPattern) {
		return false
	}
	return pathglob.NormalizeRel(rawPattern) == normalizedTarget
}

// loadLayerLocked returns the scope's own editable overlay and the effective
// inherited rules below it. Callers must hold s.mu.
func (s *ReviewStore) loadLayerLocked(scope llm.SettingsScope, projectDir string) (own ReviewConfig, inherited ReviewConfig, err error) {
	if scope != llm.SettingsScopeProject {
		if s.global != nil {
			own = normalizeReviewConfig(*s.global)
		}
		return own, normalizeReviewConfig(s.bundled), nil
	}
	if strings.TrimSpace(projectDir) == "" {
		return ReviewConfig{}, ReviewConfig{}, fmt.Errorf("%w: project directory is required", ErrReviewPathSkipInvalid)
	}
	inherited = s.bundled
	if s.global != nil {
		inherited = mergeReviewConfig(inherited, *s.global)
	}
	if cached, ok := s.projectCache[projectDir]; ok {
		return normalizeReviewConfig(cached), normalizeReviewConfig(inherited), nil
	}
	proj, ok, rejected := readProjectFile(projectDir, settingsoverlay.BasenameReview, loadReviewFile)
	if rejected != nil {
		return ReviewConfig{}, ReviewConfig{}, ErrProjectSettingsNeedRepair
	}
	if ok {
		own = normalizeReviewConfig(proj)
	}
	return own, normalizeReviewConfig(inherited), nil
}

// SkipPath atomically pauses (24h) or removes exact-path review rules for
// (tool, rawPath) under the ReviewStore mutex without overwriting concurrent
// sibling edits or weakening broader, inherited, or multi-tool rules.
func (s *ReviewStore) SkipPath(
	scope llm.SettingsScope,
	projectDir, tool, rawPath string,
	mode ReviewPathSkipMode,
	now time.Time,
) error {
	if mode != ReviewPathSkipModeDay && mode != ReviewPathSkipModeAlways {
		return fmt.Errorf("%w: unsupported skip mode %q", ErrReviewPathSkipInvalid, mode)
	}
	targetPath, err := validateSkipTargetPath(rawPath)
	if err != nil {
		return err
	}
	normalizedTool := strings.TrimSpace(tool)
	if now.IsZero() {
		now = time.Now().UTC()
	} else {
		now = now.UTC()
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	own, inherited, err := s.loadLayerLocked(scope, projectDir)
	if err != nil {
		return err
	}

	for _, rule := range inherited.ReviewPaths {
		if reviewRuleIsActive(rule, now) && reviewRuleAppliesToTool(rule, normalizedTool) && reviewPathCovers(rule.Path, targetPath) {
			return fmt.Errorf("%w: covered by inherited rule %q", ErrReviewPathSkipUnsafe, rule.Path)
		}
	}

	exactMatches := 0
	for _, rule := range own.ReviewPaths {
		if reviewRuleIsExactForTarget(rule, normalizedTool, targetPath) {
			exactMatches++
			continue
		}
		if reviewRuleIsActive(rule, now) && reviewRuleAppliesToTool(rule, normalizedTool) && reviewPathCovers(rule.Path, targetPath) {
			return fmt.Errorf("%w: covered by broader or cross-tool rule %q", ErrReviewPathSkipUnsafe, rule.Path)
		}
	}
	if exactMatches == 0 {
		return fmt.Errorf("%w: no matching exact-path rule in scope", ErrReviewPathSkipUnsafe)
	}

	updated := make([]ContentReviewRule, 0, len(own.ReviewPaths))
	until := now.Add(24 * time.Hour)
	for _, rule := range own.ReviewPaths {
		if !reviewRuleIsExactForTarget(rule, normalizedTool, targetPath) {
			updated = append(updated, rule)
			continue
		}
		if mode == ReviewPathSkipModeAlways {
			continue
		}
		paused := rule
		pausedUntil := until
		paused.DisabledUntil = &pausedUntil
		updated = append(updated, paused)
	}

	next := normalizeReviewConfig(ReviewConfig{ReviewPaths: updated})
	data, err := yaml.Marshal(next)
	if err != nil {
		return err
	}
	switch scope {
	case llm.SettingsScopeProject:
		if err := writeSettingsFile(projectReviewPath(projectDir), data); err != nil {
			return err
		}
		s.projectCache[projectDir] = next
	default:
		if err := writeSettingsFile(s.globalPath, data); err != nil {
			return err
		}
		copied := next
		s.global = &copied
	}
	return nil
}
