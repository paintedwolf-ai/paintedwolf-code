package settings

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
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
	global, err := loadReviewFile(s.globalPath)
	if err == nil {
		snap.MergedFrom = append(snap.MergedFrom, "global")
		if scope == llm.SettingsScopeProject {
			for _, rule := range global.ReviewPaths {
				snap.Inherited = append(snap.Inherited, InheritedReviewRule{Rule: rule, Origin: ReviewOriginGlobal, File: s.globalPath})
			}
		} else {
			snap.Owned = global
		}
	} else if !os.IsNotExist(err) {
		return snap, err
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
	snap, err := s.layersLocked(scope, projectDir)
	if len(snap.Rejected) > 0 {
		return ReviewSnapshot{}, ErrProjectSettingsNeedRepair
	}
	if err != nil {
		return ReviewSnapshot{}, err
	}
	if expected := strings.TrimSpace(expectedRevision); expected != "" {
		currentRev, err := reviewLayerRevision(snap.Owned)
		if err != nil {
			return ReviewSnapshot{}, err
		}
		if currentRev != expected {
			return ReviewSnapshot{}, ErrReviewRevisionConflict
		}
	}

	next := normalizeReviewConfig(cfg)
	data, err := yaml.Marshal(next)
	if err != nil {
		return ReviewSnapshot{}, err
	}
	path := s.globalPath
	if scope == llm.SettingsScopeProject {
		path = projectReviewPath(projectDir)
	}
	if err := writeSettingsFile(path, data); err != nil {
		return ReviewSnapshot{}, err
	}
	return s.snapshotLocked(scope, projectDir)
}
