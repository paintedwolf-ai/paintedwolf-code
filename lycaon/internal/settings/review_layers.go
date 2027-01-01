package settings

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/lycaon/lycaon/internal/llm"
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

// layersLocked reads each layer once for policy, presentation and revision checks.
func (s *ReviewStore) layersLocked(scope llm.SettingsScope, projectDir string) (ReviewSnapshot, error) {
	snap := ReviewSnapshot{MergedFrom: []string{"bundled"}}
	for _, rule := range s.bundled.ReviewPaths {
		snap.Inherited = append(snap.Inherited, InheritedReviewRule{Rule: rule, Origin: ReviewOriginBundled})
	}
	global, err := s.global.Read()
	if err != nil {
		return snap, err
	}
	if global != nil {
		snap.MergedFrom = append(snap.MergedFrom, "global")
		if scope == llm.SettingsScopeProject {
			for _, rule := range global.ReviewPaths {
				snap.Inherited = append(snap.Inherited, InheritedReviewRule{Rule: rule, Origin: ReviewOriginGlobal, File: s.globalPath})
			}
		} else {
			snap.Owned = *global
		}
	}
	if scope == llm.SettingsScopeProject {
		project, ok, rejected := s.readProject(projectDir)
		if ok {
			snap.MergedFrom = append(snap.MergedFrom, "project")
			snap.Owned = project
		}
		snap.Rejected = rejections(rejected)
	}
	for _, entry := range snap.Inherited {
		snap.Effective.ReviewPaths = append(snap.Effective.ReviewPaths, entry.Rule)
	}
	snap.Effective.ReviewPaths = append(snap.Effective.ReviewPaths, snap.Owned.ReviewPaths...)
	for _, rejection := range snap.Rejected {
		snap.Effective.ReviewPaths = append(snap.Effective.ReviewPaths, reviewEverythingRule(rejection))
	}
	return snap, nil
}

func (s *ReviewStore) Snapshot(scope llm.SettingsScope, projectDir string) (ReviewSnapshot, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.snapshotLocked(scope, projectDir)
}

func (s *ReviewStore) snapshotLocked(scope llm.SettingsScope, projectDir string) (ReviewSnapshot, error) {
	snap, err := s.layersLocked(scope, projectDir)
	if err != nil {
		return ReviewSnapshot{}, err
	}
	rev, err := reviewLayerRevision(snap.Owned)
	if err != nil {
		return ReviewSnapshot{}, err
	}
	snap.Revision = rev
	return snap, nil
}

// PutScoped writes cfg to the requested scope and returns the resulting snapshot,
// both under s.mu.Lock(). When expectedRevision is non-empty, it verifies the live
// owned layer still matches expectedRevision before writing, returning
// ErrReviewRevisionConflict if a concurrent sibling save modified the layer.
func (s *ReviewStore) PutScoped(scope llm.SettingsScope, projectDir string, cfg ReviewConfig, expectedRevision string) (ReviewSnapshot, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if scope == llm.SettingsScopeProject && strings.TrimSpace(projectDir) == "" {
		return ReviewSnapshot{}, fmt.Errorf("project directory is required")
	}
	next := normalizeReviewConfig(cfg)
	if scope != llm.SettingsScopeProject {
		if err := s.global.Update(func(current *ReviewConfig) (*ReviewConfig, error) {
			var owned ReviewConfig
			if current != nil {
				owned = *current
			}
			return &next, checkReviewRevision(owned, expectedRevision)
		}); err != nil {
			return ReviewSnapshot{}, err
		}
		return s.snapshotLocked(scope, projectDir)
	}
	snap, err := s.layersLocked(scope, projectDir)
	if len(snap.Rejected) > 0 {
		return ReviewSnapshot{}, ErrProjectSettingsNeedRepair
	}
	if err != nil {
		return ReviewSnapshot{}, err
	}
	if err := checkReviewRevision(snap.Owned, expectedRevision); err != nil {
		return ReviewSnapshot{}, err
	}
	data, err := yaml.Marshal(next)
	if err != nil {
		return ReviewSnapshot{}, err
	}
	if err := writeSettingsFile(projectReviewPath(projectDir), data); err != nil {
		return ReviewSnapshot{}, err
	}
	return s.snapshotLocked(scope, projectDir)
}

// checkReviewRevision refuses a replacement of rules other than those expected.
func checkReviewRevision(owned ReviewConfig, expected string) error {
	if expected = strings.TrimSpace(expected); expected == "" {
		return nil
	}
	revision, err := reviewLayerRevision(owned)
	if err == nil && revision != expected {
		err = ErrReviewRevisionConflict
	}
	return err
}
