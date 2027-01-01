package sourcescope

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"path"
	"path/filepath"
	"strings"
	"sync"

	"github.com/go-git/go-git/v5/plumbing/format/gitignore"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/scopedstore"
	"github.com/lycaon/lycaon/internal/settingsoverlay"
)

// Exclusion reasons become boundary details.
const (
	ReasonFloor    = "floor"
	ReasonDeclared = "declared"
	ReasonIgnored  = "ignored"
	// ReasonOmitted marks a folder the caller observes elsewhere or never records.
	ReasonOmitted = "omitted"

	reasonUnavailable = "project policy unavailable"
)

// Scope applies one plane's admission policy and is safe for concurrent use.
type Scope struct {
	unavailable  error
	root         string
	plane        Plane
	floor        []gitignore.Pattern
	include      []gitignore.Pattern
	exclude      []gitignore.Pattern
	deferred     []gitignore.Pattern
	collapsed    []gitignore.Pattern
	boundaries   []string
	identity     string
	omitted      map[string]struct{}
	rootBoundary string
	// controlPlane is set when the root meets the engine's own state.
	controlPlane *confine.ControlPlane

	mu   sync.Mutex
	own  *scopedstore.LRU[directoryRules]
	dirs map[string]dirDecision
}

type dirDecision struct {
	detail string
	prune  bool
}

type Options struct {
	Plane Plane
	// Floor patterns exclude paths at any depth and take precedence over project settings.
	Floor    []string
	Declared Declared
	// Omit names root-relative folders the scope never enters.
	Omit []string
}

func New(root string, opts Options) *Scope {
	raw, err := json.Marshal(opts)
	if err != nil {
		panic(fmt.Errorf("encode source scope identity: %w", err))
	}
	digest := sha256.Sum256(raw)
	s := &Scope{
		root:     root,
		plane:    opts.Plane,
		identity: hex.EncodeToString(digest[:]),
		own:      scopedstore.New[directoryRules](scopeIgnoreDirectoryLimit),
		dirs:     make(map[string]dirDecision),
	}
	s.floor = patternsAtAnyDepth(opts.Floor)
	for _, rel := range opts.Omit {
		if rel = cleanRel(rel); rel != "." {
			if s.omitted == nil {
				s.omitted = make(map[string]struct{})
			}
			s.omitted[rel] = struct{}{}
		}
	}
	s.deferred = patternsAtAnyDepth(opts.Plane.DeferredDirectories)
	s.collapsed = patternsAtAnyDepth(opts.Plane.CollapsedDirectories)
	s.boundaries = append([]string(nil), opts.Plane.BoundaryDirectories...)
	s.rootBoundary, s.controlPlane = observationFacts(root)
	for _, p := range opts.Declared.Include {
		s.include = append(s.include, parsePattern(p, nil))
	}
	for _, p := range opts.Declared.Exclude {
		s.exclude = append(s.exclude, parsePattern(p, nil))
	}
	return s
}

// Multi-segment patterns also match below the root.
func patternsAtAnyDepth(raw []string) []gitignore.Pattern {
	out := make([]gitignore.Pattern, 0, len(raw))
	for _, p := range raw {
		p = strings.Trim(strings.TrimSpace(p), "/")
		if p == "" {
			continue
		}
		if strings.Contains(p, "/") && !strings.HasPrefix(p, "**/") {
			p = "**/" + p
		}
		out = append(out, parsePattern(p, nil))
	}
	return out
}

// Err reports a failed read of an applicable project policy. Nil scopes have no project restrictions.
func (s *Scope) Err() error {
	if s == nil {
		return nil
	}
	return s.unavailable
}

// Identity covers admission options; ignore-file changes are tracked by the source watcher.
func (s *Scope) Identity() string { return s.identity }

func (s *Scope) Budgets() sandbox.SurveyBudgets { return s.plane.Budgets }

func (s *Scope) SurveyOptions(base sandbox.SurveyOptions) sandbox.SurveyOptions {
	base.Scope = s
	base.Budgets = s.plane.Budgets
	return base
}

// PruneDir assumes all ancestor directories were admitted.
func (s *Scope) PruneDir(rel, _ string) (string, bool) {
	if s.unavailable != nil {
		return reasonUnavailable, true
	}
	rel = cleanRel(rel)
	if rel == "." {
		return "", false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.decideDirLocked(rel)
}

// DeferDir assigns traversal priority without excluding paths.
func (s *Scope) DeferDir(rel, _ string) bool {
	return s.matchesOrIgnored(rel, s.deferred)
}

// CollapseDir reports whether a recursive expansion leaves rel closed.
func (s *Scope) CollapseDir(rel, _ string) bool {
	return s.matchesOrIgnored(rel, s.collapsed)
}

// Ignored directories count only when the plane reads ignore files for priority.
func (s *Scope) matchesOrIgnored(rel string, patterns []gitignore.Pattern) bool {
	rel = cleanRel(rel)
	if rel == "." {
		return false
	}
	segments := strings.Split(rel, "/")
	if matchAny(patterns, segments, true) == gitignore.Exclude {
		return true
	}
	if !s.plane.DeferIgnored {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.ignoredLocked(segments, true)
}

// AdmitFile assumes the parent directory was admitted.
func (s *Scope) AdmitFile(rel, _ string) bool {
	_, prune := s.pruneFile(rel)
	return !prune
}

func (s *Scope) pruneFile(rel string) (string, bool) {
	if s.unavailable != nil {
		return reasonUnavailable, true
	}
	rel = cleanRel(rel)
	if rel == "." {
		return ReasonFloor, true
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.decideLocked(rel, false)
}

// Exclusion names the rule that leaves an entry out, or "" when none does. It
// assumes the parent directory was admitted.
func (s *Scope) Exclusion(rel string, isDir bool) string {
	prune := s.pruneFile
	if isDir {
		prune = func(rel string) (string, bool) { return s.PruneDir(rel, "") }
	}
	if reason, out := prune(rel); out {
		return reason
	}
	return ""
}

// AdmitPath checks the entry and every ancestor for paths received outside a directory walk.
func (s *Scope) AdmitPath(rel string, isDir bool) bool {
	if s.unavailable != nil {
		return false
	}
	rel = cleanRel(rel)
	if rel == "." {
		return true
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	segments := strings.Split(rel, "/")
	for i := 1; i < len(segments); i++ {
		if _, prune := s.decideDirLocked(strings.Join(segments[:i], "/")); prune {
			return false
		}
	}
	if isDir {
		_, prune := s.decideDirLocked(rel)
		return !prune
	}
	_, prune := s.decideLocked(rel, false)
	return !prune
}

func (s *Scope) decideDirLocked(rel string) (string, bool) {
	if d, ok := s.dirs[rel]; ok {
		return d.detail, d.prune
	}
	detail, prune := s.decideLocked(rel, true)
	s.dirs[rel] = dirDecision{detail: detail, prune: prune}
	return detail, prune
}

// The floor takes precedence over project declarations and ignore files.
func (s *Scope) decideLocked(rel string, isDir bool) (string, bool) {
	if settingsoverlay.IsRecoveryRelPath(rel) || settingsoverlay.HasRecoverySegment(rel) {
		return ReasonFloor, true
	}
	if _, omitted := s.omitted[rel]; omitted {
		return ReasonOmitted, true
	}
	segments := strings.Split(rel, "/")
	if matchAny(s.floor, segments, isDir) == gitignore.Exclude {
		return ReasonFloor, true
	}
	if matchAny(s.exclude, segments, isDir) == gitignore.Exclude {
		return ReasonDeclared, true
	}
	if matchAny(s.include, segments, isDir) == gitignore.Exclude {
		// Explicit includes override ignore files.
		return "", false
	}
	if s.plane.IgnoreFiles && s.ignoredLocked(segments, isDir) {
		return ReasonIgnored, true
	}
	return "", false
}

func (s *Scope) ignoredLocked(segments []string, isDir bool) bool {
	stack := make([][]gitignore.Pattern, 0, len(segments))
	stack = append(stack, s.ownLocked(".").patterns)
	for i := 1; i < len(segments); i++ {
		stack = append(stack, s.ownLocked(strings.Join(segments[:i], "/")).patterns)
	}
	return lastMatch(stack, segments, isDir) == gitignore.Exclude
}

func (s *Scope) ownLocked(relDir string) directoryRules {
	if rules, ok := s.own.Load(relDir); ok {
		return rules
	}
	rules := readDirectoryRules(s.root, relDir)
	s.own.Store(relDir, rules)
	return rules
}

// UnreadRules names the topmost folder at or above relDir whose ignore rules
// apply here and could not be read, with the error; it returns no error when
// every rule for relDir is known.
func (s *Scope) UnreadRules(relDir string) (dir string, err error) {
	if !s.plane.IgnoreFiles {
		return "", nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.ownLocked(".").err; err != nil {
		return ".", err
	}
	relDir = cleanRel(relDir)
	if relDir == "." {
		return "", nil
	}
	segments := strings.Split(relDir, "/")
	for i := range segments {
		dir := strings.Join(segments[:i+1], "/")
		if err := s.ownLocked(dir).err; err != nil {
			return dir, err
		}
	}
	return "", nil
}

// Any match counts, including negated patterns; the caller determines inclusion or exclusion.
func matchAny(patterns []gitignore.Pattern, segments []string, isDir bool) gitignore.MatchResult {
	for i := len(patterns) - 1; i >= 0; i-- {
		if patterns[i].Match(segments, isDir) != gitignore.NoMatch {
			return gitignore.Exclude
		}
	}
	return gitignore.NoMatch
}

func cleanRel(rel string) string {
	rel = strings.Trim(strings.TrimSpace(filepath.ToSlash(rel)), "/")
	if rel == "" {
		return "."
	}
	return path.Clean(rel)
}
