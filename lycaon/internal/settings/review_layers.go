package settings

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/lycaon/lycaon/internal/llm"
	"gopkg.in/yaml.v3"
)

// ErrReviewRevisionConflict reports that a full review-settings replacement
// targeted a stale revision after a concurrent sibling update.
var ErrReviewRevisionConflict = errors.New("review settings changed after they were loaded")

// ReviewSnapshot captures effective, scope-owned, and inherited review rules
// alongside a canonical revision digest from a single mutex-guarded read.
type ReviewSnapshot struct {
	Effective  ReviewConfig
	Owned      ReviewConfig
	Inherited  []InheritedReviewRule
	MergedFrom []string
	Rejected   []ProjectRejection
	Revision   string
}

func reviewLayerRevision(cfg ReviewConfig) (string, error) {
	normalized := normalizeReviewConfig(cfg)
	encoded, err := json.Marshal(normalized.ReviewPaths)
	if err != nil {
		return "", fmt.Errorf("marshal review layer revision: %w", err)
	}
	sum := sha256.Sum256(encoded)
	return hex.EncodeToString(sum[:]), nil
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
		return ReviewConfig{}, ReviewConfig{}, fmt.Errorf("project directory is required")
	}
	inherited = s.bundled
	if s.global != nil {
		inherited = mergeReviewConfig(inherited, *s.global)
	}
	proj, ok, rejected := s.readProject(projectDir)
	if rejected != nil {
		return ReviewConfig{}, ReviewConfig{}, ErrProjectSettingsNeedRepair
	}
	if ok {
		own = normalizeReviewConfig(proj)
	}
	return own, normalizeReviewConfig(inherited), nil
}

// Snapshot returns effective, owned, and inherited review rules from one
// atomic read under s.mu.RLock().
func (s *ReviewStore) Snapshot(scope llm.SettingsScope, projectDir string) (ReviewSnapshot, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	snap := ReviewSnapshot{
		MergedFrom: []string{"bundled"},
	}
	for _, rule := range normalizeReviewConfig(s.bundled).ReviewPaths {
		snap.Inherited = append(snap.Inherited, InheritedReviewRule{Rule: rule, Origin: ReviewOriginBundled})
	}
	if scope != llm.SettingsScopeProject {
		if s.global != nil {
			snap.Owned = normalizeReviewConfig(*s.global)
			snap.MergedFrom = append(snap.MergedFrom, "global")
		}
		snap.Effective = mergeReviewConfig(s.bundled, snap.Owned)
	} else {
		inheritedCfg := s.bundled
		if s.global != nil {
			inheritedCfg = mergeReviewConfig(inheritedCfg, *s.global)
			snap.MergedFrom = append(snap.MergedFrom, "global")
			for _, rule := range normalizeReviewConfig(*s.global).ReviewPaths {
				snap.Inherited = append(snap.Inherited, InheritedReviewRule{Rule: rule, Origin: ReviewOriginGlobal, File: s.globalPath})
			}
		}
		if projectDir != "" {
			proj, ok, rejected := s.readProject(projectDir)
			switch {
			case ok:
				snap.Owned = normalizeReviewConfig(proj)
				snap.MergedFrom = append(snap.MergedFrom, "project")
				snap.Effective = mergeReviewConfig(inheritedCfg, snap.Owned)
			case rejected != nil:
				snap.Rejected = rejections(rejected)
				snap.Effective = mergeReviewConfig(inheritedCfg, ReviewConfig{ReviewPaths: []ContentReviewRule{reviewEverythingRule(*rejected)}})
			default:
				snap.Effective = normalizeReviewConfig(inheritedCfg)
			}
		} else {
			snap.Effective = normalizeReviewConfig(inheritedCfg)
		}
	}

	rev, err := reviewLayerRevision(snap.Owned)
	if err != nil {
		return ReviewSnapshot{}, err
	}
	snap.Revision = rev
	return snap, nil
}

// PutScoped writes cfg to the requested scope under s.mu.Lock(). When
// expectedRevision is non-empty, it verifies the live owned layer still matches
// expectedRevision before writing, returning ErrReviewRevisionConflict if a
// concurrent sibling save modified the layer.
func (s *ReviewStore) PutScoped(scope llm.SettingsScope, projectDir string, cfg ReviewConfig, expectedRevision string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	own, _, err := s.loadLayerLocked(scope, projectDir)
	if err != nil {
		return err
	}
	if expected := strings.TrimSpace(expectedRevision); expected != "" {
		currentRev, err := reviewLayerRevision(own)
		if err != nil {
			return err
		}
		if currentRev != expected {
			return ErrReviewRevisionConflict
		}
	}

	next := normalizeReviewConfig(cfg)
	data, err := yaml.Marshal(next)
	if err != nil {
		return err
	}
	switch scope {
	case llm.SettingsScopeProject:
		if err := writeSettingsFile(projectReviewPath(projectDir), data); err != nil {
			return err
		}
	default:
		if err := writeSettingsFile(s.globalPath, data); err != nil {
			return err
		}
		copied := next
		s.global = &copied
	}
	return nil
}
