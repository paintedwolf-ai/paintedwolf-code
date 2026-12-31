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
// targeted a stale revision after a concurrent skip or sibling update.
var ErrReviewRevisionConflict = errors.New("review settings changed after they were loaded")

// ReviewSnapshot captures effective, scope-owned, and inherited review rules
// alongside a canonical revision digest from a single mutex-guarded read.
type ReviewSnapshot struct {
	Effective  ReviewConfig
	Owned      ReviewConfig
	Inherited  ReviewConfig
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

// Snapshot returns effective, owned, and inherited review rules from one
// atomic read under s.mu.RLock().
func (s *ReviewStore) Snapshot(scope llm.SettingsScope, projectDir string) (ReviewSnapshot, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.snapshotLocked(scope, projectDir)
}

func (s *ReviewStore) snapshotLocked(scope llm.SettingsScope, projectDir string) (ReviewSnapshot, error) {

	snap := ReviewSnapshot{
		MergedFrom: []string{"bundled"},
	}
	if scope != llm.SettingsScopeProject {
		snap.Inherited = normalizeReviewConfig(s.bundled)
		if s.global != nil {
			snap.Owned = normalizeReviewConfig(*s.global)
			snap.MergedFrom = append(snap.MergedFrom, "global")
		}
		snap.Effective = mergeReviewConfig(snap.Inherited, snap.Owned)
	} else {
		inherited := s.bundled
		if s.global != nil {
			inherited = mergeReviewConfig(inherited, *s.global)
			snap.MergedFrom = append(snap.MergedFrom, "global")
		}
		snap.Inherited = normalizeReviewConfig(inherited)
		if projectDir != "" {
			proj, ok, rejected := s.readProject(projectDir)
			switch {
			case ok:
				snap.Owned = normalizeReviewConfig(proj)
				snap.MergedFrom = append(snap.MergedFrom, "project")
				snap.Effective = mergeReviewConfig(snap.Inherited, snap.Owned)
			case rejected != nil:
				snap.Rejected = rejections(rejected)
				snap.Effective = mergeReviewConfig(snap.Inherited, ReviewConfig{ReviewPaths: []ContentReviewRule{reviewEverythingRule(*rejected)}})
			default:
				snap.Effective = snap.Inherited
			}
		} else {
			snap.Effective = snap.Inherited
		}
	}

	rev, err := reviewLayerRevision(snap.Owned)
	if err != nil {
		return ReviewSnapshot{}, err
	}
	snap.Revision = rev
	return snap, nil
}

// PutScoped writes cfg to the requested scope under s.mu.Lock() and returns
// the resulting snapshot captured under the same lock. When expectedRevision is
// non-empty, it verifies the live owned layer still matches expectedRevision
// before writing, returning ErrReviewRevisionConflict if a concurrent skip-path
// or sibling save modified the layer.
func (s *ReviewStore) PutScoped(scope llm.SettingsScope, projectDir string, cfg ReviewConfig, expectedRevision string) (ReviewSnapshot, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	own, _, err := s.loadLayerLocked(scope, projectDir)
	if err != nil {
		return ReviewSnapshot{}, err
	}
	if expected := strings.TrimSpace(expectedRevision); expected != "" {
		currentRev, err := reviewLayerRevision(own)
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
	switch scope {
	case llm.SettingsScopeProject:
		if err := writeSettingsFile(projectReviewPath(projectDir), data); err != nil {
			return ReviewSnapshot{}, err
		}
	default:
		if err := writeSettingsFile(s.globalPath, data); err != nil {
			return ReviewSnapshot{}, err
		}
		copied := next
		s.global = &copied
	}
	return s.snapshotLocked(scope, projectDir)
}
