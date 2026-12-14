package sourcesnapshot

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"os"
	"path"
	"sort"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/backgroundwork"
	"github.com/lycaon/lycaon/internal/repochange"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/sourcescope"
)

// Delta capture settles through the watcher barrier up to deltaQuietWait,
// falling back to a deltaQuietGrace timed wait when a root's barrier cannot be proven.
const (
	deltaQuietGrace = 150 * time.Millisecond
	deltaQuietWait  = 750 * time.Millisecond
)

type rootCapture struct {
	candidate *rootCandidate
	plan      deltaPlan
}

func (s *Store) converge(ctx context.Context, req Request, onReadStart func()) (Snapshot, uint64, bool, error) {
	if !req.Unwatched {
		for _, root := range req.Roots {
			repochange.EnsureRoot(ctx, root.Path)
		}
	}
	rootRelease, err := s.acquireRootStorage(ctx, req.Roots, true)
	if err != nil {
		return Snapshot{}, 0, false, err
	}
	defer rootRelease()
	if onReadStart != nil {
		onReadStart()
	}

	started := time.Now()
	unsettledWait := false
	captures := make([]rootCapture, 0, len(req.Roots))
	defer func() {
		for _, capture := range captures {
			capture.candidate.close(context.WithoutCancel(ctx), s)
		}
	}()
	for _, root := range req.Roots {
		rootReq := req
		var plan deltaPlan
		// Content verification reads every file; incremental capture settles the watcher first.
		if req.Verify == VerifyContent {
			plan = deltaPlan{upTo: s.deltas.sequence(), reason: SurveyExplicitVerifyContent}
		} else if req.Unwatched {
			plan = deltaPlan{upTo: s.deltas.sequence(), reason: SurveyIncompleteWatcher}
		} else {
			switch repochange.SettleRootStatus(ctx, root.Path, deltaQuietWait) {
			case repochange.SettleQuiet, repochange.SettleUnwatched:
				plan = s.deltas.begin(root.Path, s.scopeFor(ctx, req, root).Identity())
			case repochange.SettleUnproven:
				if req.Settle {
					// No sentinel barrier covers every stream for this root: verify
					// admitted content directly instead of trusting the watcher.
					rootReq.Verify = VerifyContent
					plan = deltaPlan{upTo: s.deltas.sequence(), reason: SurveyIncompleteWatcher}
				} else {
					if !repochange.WaitQuiet(ctx, root.Path, deltaQuietGrace, deltaQuietWait) {
						unsettledWait = true
					}
					plan = s.deltas.begin(root.Path, s.scopeFor(ctx, req, root).Identity())
				}
			default:
				unsettledWait = true
				plan = s.deltas.begin(root.Path, s.scopeFor(ctx, req, root).Identity())
			}
		}
		candidate, err := s.candidate(ctx, rootReq, root, plan)
		if err != nil {
			return Snapshot{}, 0, false, err
		}
		captures = append(captures, rootCapture{candidate: candidate, plan: plan})
	}

	stalled := 0
	for pass := 1; pass <= maxConvergePasses; pass++ {
		moved := false
		for i := range captures {
			capture := &captures[i]
			c := capture.candidate
			root := c.root
			switch {
			case c.unstableFiles():
				moved = true
			case req.Unwatched || !repochange.Coverage(root.Path).Complete:
				// Incomplete watcher coverage requires a confirming survey.
				if c.surveyed && !c.confirmed {
					reads, err := s.confirm(ctx, req, c)
					if err != nil {
						return Snapshot{}, 0, false, err
					}
					if reads > 0 {
						moved = true
					}
				}
			case s.deltas.moved(root.Path, capture.plan):
				moved = true
				next := s.deltas.pending(root.Path, capture.plan)
				if next.rescope {
					// A changed ignore file re-reads its directory under rules read now.
					c.scope = s.scopeFor(ctx, req, root)
				}
				if next.overflow {
					if err := s.resurvey(ctx, req, c, SurveyPhaseResurvey, SurveyOverflow); err != nil {
						return Snapshot{}, 0, false, err
					}
				} else if err := s.applyDelta(ctx, req, c, next.paths); err != nil {
					return Snapshot{}, 0, false, err
				}
				capture.plan = next
			}
		}
		if !moved {
			quality := CaptureExact
			if unsettledWait {
				quality = CaptureObserved
			}
			return s.publishCandidates(ctx, req, captures, quality, started)
		}
		stalled++
		slog.DebugContext(ctx, "source observation pass",
			"roots_key", rootsKey(req.Roots), "pass", pass, "stalled", stalled)
		if stalled >= maxStalledPasses+1 {
			break
		}
	}
	// Stable reads with complete coverage are exact as of the captured plans.
	unstable := 0
	quality := CaptureExact
	if unsettledWait {
		quality = CaptureObserved
	}
	for _, capture := range captures {
		c := capture.candidate
		unstable += len(c.unstable)
		if len(c.unstable) > 0 || req.Unwatched || !repochange.Coverage(c.root.Path).Complete {
			quality = CaptureObserved
		}
	}
	slog.InfoContext(ctx, "source snapshot published while the tree was still moving",
		"roots_key", rootsKey(req.Roots), "stalled_passes", stalled, "uncapturable", unstable, "quality", string(quality))
	return s.publishCandidates(ctx, req, captures, quality, started)
}

// candidate applies retained deltas when the covered manifest is still held.
func (s *Store) candidate(ctx context.Context, req Request, root Root, plan deltaPlan) (*rootCandidate, error) {
	if plan.covered == "" {
		reason := plan.reason
		if reason == "" {
			reason = SurveyNoCoveredHead
		}
		return s.survey(ctx, req, root, SurveyPhaseInitial, reason)
	}
	scope := s.scopeFor(ctx, req, root)
	if err := scope.Err(); err != nil {
		return nil, err
	}
	if scope.Identity() != plan.scopeID {
		return s.survey(ctx, req, root, SurveyPhaseInitial, SurveyScopeMismatch)
	}
	held := s.pins.holdManifests(plan.covered)
	if _, err := s.queries.GetSourceManifest(ctx, plan.covered); err != nil {
		held.release()
		if !errors.Is(err, sql.ErrNoRows) {
			return nil, err
		}
		return s.survey(ctx, req, root, SurveyPhaseInitial, SurveyMissingManifest)
	}
	baseline, err := s.newObserved(ctx, root.Path)
	if err != nil {
		held.release()
		return nil, err
	}
	c := &rootCandidate{
		root: root, scope: scope, baseline: baseline,
		ids:        &identifier{root: root.Path},
		boundaries: make(map[string]Boundary),
		base:       plan.covered, overrides: make(map[string]*Entry),
		pin: held,
	}
	c.baseLayout, err = s.manifestLayout(ctx, plan.covered)
	if err != nil {
		c.close(ctx, s)
		return nil, err
	}
	for _, b := range plan.boundaries {
		c.boundaries[b.Path] = b
	}
	if err := s.applyDelta(ctx, req, c, plan.paths); err != nil {
		c.close(ctx, s)
		return nil, err
	}
	return c, nil
}

// survey reuses verified content identities for unchanged files.
func (s *Store) survey(ctx context.Context, req Request, root Root, phase SurveyPhase, reason SurveyReason) (*rootCandidate, error) {
	s.deltas.diag.recordSurvey(ctx, req, root, phase, reason)
	if s.onSurvey != nil {
		s.onSurvey(root.Path)
	}
	baseline, err := s.newObserved(ctx, root.Path)
	if err != nil {
		return nil, err
	}
	c := &rootCandidate{
		root: root, scope: s.scopeFor(ctx, req, root), baseline: baseline,
		ids:        &identifier{root: root.Path, eager: true},
		boundaries: make(map[string]Boundary), surveyed: true,
		build: newBuildID(), pin: s.pins.holdManifests(),
	}
	files := 0
	boundaries, err := admittedFiles(ctx, root, c.scope, func(ref fileRef) error {
		files++
		return s.captureInto(ctx, req, c, ref)
	})
	if err != nil {
		c.close(ctx, s)
		return nil, err
	}
	if err := errors.Join(c.flushStaging(ctx, s), c.baseline.flush(ctx, s)); err != nil {
		c.close(ctx, s)
		return nil, err
	}
	for _, b := range boundaries {
		c.boundaries[b.Path] = b
	}
	if err := s.forgetVanished(ctx, c); err != nil {
		c.close(ctx, s)
		return nil, err
	}
	slog.DebugContext(ctx, "source snapshot root surveyed",
		"root", root.Path, "files", files, "boundaries", len(boundaries),
		"verify", string(req.Verify), "reused", c.baseline.hits, "hashed", c.baseline.reads)
	return c, nil
}

func (s *Store) resurvey(ctx context.Context, req Request, c *rootCandidate, phase SurveyPhase, reason SurveyReason) error {
	fresh, err := s.survey(ctx, req, c.root, phase, reason)
	if err != nil {
		return err
	}
	old := *c
	*c = *fresh
	old.close(ctx, s)
	return nil
}

// confirm reports new reads or a changed manifest after resurveying.
func (s *Store) confirm(ctx context.Context, req Request, c *rootCandidate) (int, error) {
	before, err := c.manifest(ctx, s)
	if err != nil {
		return 0, err
	}
	// The earlier build's chunks stay pinned until this candidate closes.
	earlier := s.pins.holdManifests(before.id)
	defer earlier.release()
	if err := s.resurvey(ctx, req, c, SurveyPhaseConfirm, SurveyIncompleteWatcher); err != nil {
		return 0, err
	}
	c.confirmed = true
	after, err := c.manifest(ctx, s)
	if err != nil {
		return 0, err
	}
	if before.id != after.id {
		return 1, nil
	}
	return c.baseline.reads, nil
}

// applyDelta surveys changed subtrees and removes vanished paths.
func (s *Store) applyDelta(ctx context.Context, req Request, c *rootCandidate, paths []string) error {
	resolved, reason := resolveDeltaPaths(c, paths)
	if reason != "" {
		return s.resurvey(ctx, req, c, SurveyPhaseResurvey, reason)
	}
	for _, rel := range resolved {
		if err := ctx.Err(); err != nil {
			return err
		}
		if rel == "." {
			return s.resurvey(ctx, req, c, SurveyPhaseResurvey, SurveyOverflow)
		}
		abs := absPath(c.root.Path, rel)
		info, err := os.Lstat(abs)
		switch {
		case err != nil && os.IsNotExist(err):
			if err := c.drop(ctx, s, rel); err != nil {
				return err
			}
		case err != nil:
			return err
		case info.IsDir():
			if err := c.drop(ctx, s, rel); err != nil {
				return err
			}
			if !c.scope.AdmitPath(rel, true) {
				continue
			}
			boundaries, err := admittedUnder(ctx, c.root, c.scope, rel, func(ref fileRef) error {
				return s.captureInto(ctx, req, c, ref)
			})
			if err != nil {
				return err
			}
			for _, b := range boundaries {
				c.boundaries[b.Path] = b
			}
		default:
			if err := c.drop(ctx, s, rel); err != nil {
				return err
			}
			if !info.Mode().IsRegular() || !c.scope.AdmitPath(rel, false) {
				continue
			}
			if err := s.captureInto(ctx, req, c, fileRef{Path: rel, Abs: abs}); err != nil {
				return err
			}
		}
	}
	return errors.Join(c.flushStaging(ctx, s), c.baseline.flush(ctx, s))
}

func (s *Store) captureInto(ctx context.Context, req Request, c *rootCandidate, ref fileRef) error {
	release, err := s.broker.Acquire(ctx, backgroundwork.Request{
		Key: c.root.Path + ":snapshot", Lane: c.root.Path,
		Priority:  backgroundwork.PriorityIntegrity,
		Resources: []backgroundwork.Resource{backgroundwork.ResourceIO},
	})
	if err != nil {
		return err
	}
	entry, err := s.identify(ctx, c.baseline, c.ids, ref, req.Verify)
	release()
	switch {
	case errors.Is(err, errVanished), errors.Is(err, errSkipped):
		return nil
	case errors.Is(err, errUnstable):
		c.unstable = append(c.unstable, ref.Path)
		return nil
	case err != nil:
		_ = c.baseline.flush(ctx, s)
		return err
	}
	if err := c.put(ctx, s, entry); err != nil {
		return err
	}
	if len(c.baseline.pending) >= observationFlushEvery {
		return c.baseline.flush(ctx, s)
	}
	return nil
}

func (s *Store) publishCandidates(ctx context.Context, req Request, captures []rootCapture, quality CaptureQuality, started time.Time) (Snapshot, uint64, bool, error) {
	roots := make([]publishedRoot, 0, len(captures))
	// Retained budget boundaries keep the snapshot admission bounded.
	admission := AdmissionScope
	var minUpTo uint64
	for i, capture := range captures {
		if i == 0 || capture.plan.upTo < minUpTo {
			minUpTo = capture.plan.upTo
		}
		c := capture.candidate
		manifest, err := c.manifest(ctx, s)
		if err != nil {
			return Snapshot{}, 0, false, err
		}
		root := publishedRoot{root: c.root, manifest: manifest}
		for _, b := range c.boundaries {
			root.boundaries = append(root.boundaries, b)
			if b.Reason == string(sandbox.BoundaryUnreadable) {
				quality = CaptureObserved
			}
			if b.Budgeted() {
				admission = AdmissionScopeBounded
			}
		}
		roots = append(roots, root)
	}
	snapshot, err := s.publish(ctx, req, roots, quality, admission)
	if err != nil {
		return Snapshot{}, 0, false, err
	}
	allExact := !req.Unwatched && quality == CaptureExact
	if !req.Unwatched {
		_, storedManifests, err := s.load(ctx, snapshot.ID)
		if err != nil {
			return Snapshot{}, 0, false, err
		}
		for i, capture := range captures {
			c := capture.candidate
			exact := quality == CaptureExact && repochange.Coverage(c.root.Path).Complete
			if !exact {
				allExact = false
			}
			s.deltas.coveredBy(c.root.Path, storedManifests[i], roots[i].boundaries, c.scope.Identity(), capture.plan.upTo, exact)
		}
	}
	slog.InfoContext(ctx, "source snapshot published",
		"roots_key", snapshot.RootsKey, "snapshot_id", snapshot.ID, "files", snapshot.FileCount,
		"boundaries", len(snapshot.Boundaries), "unobserved", len(snapshot.Unobserved()),
		"quality", string(quality), "admission", string(admission), "duration_ms", time.Since(started).Milliseconds())
	return snapshot, minUpTo, allExact, nil
}

func (s *Store) scopeFor(ctx context.Context, req Request, root Root) *sourcescope.Scope {
	if req.Scope != nil {
		return req.Scope
	}
	s.mu.Lock()
	provider := s.scopes
	s.mu.Unlock()
	return provider.Capture(ctx, root.Path)
}

// resolveDeltaPaths reconciles incoming delta paths with carried and newly
// crossed budget boundaries. A non-empty SurveyReason requires a full root
// resurvey to preserve parity with direct capture.
func resolveDeltaPaths(c *rootCandidate, paths []string) ([]string, SurveyReason) {
	collapsed := collapsePaths(paths)
	if len(collapsed) == 0 {
		return nil, ""
	}
	var nestedBudgeted []Boundary
	for _, b := range c.boundaries {
		if !b.Budgeted() {
			continue
		}
		if b.Path == "." || b.Reason == string(sandbox.BoundaryWalkBudget) {
			return nil, SurveyBudgetBoundary
		}
		nestedBudgeted = append(nestedBudgeted, b)
	}
	budgets := c.scope.Budgets()
	if len(nestedBudgeted) == 0 && budgets.DirectoryEntries <= 0 {
		return collapsed, ""
	}
	needsRootResurvey := budgets.SubtreeEntries > 0 || budgets.WalkEntries > 0
	var checkedDirs map[string]bool
	remapped := false
	out := make([]string, 0, len(collapsed))
	for _, rel := range collapsed {
		if rel == "." {
			return nil, SurveyOverflow
		}
		mapped := rel
		for _, b := range nestedBudgeted {
			if rel != b.Path && !underDir(rel, b.Path) && !underDir(b.Path, rel) {
				continue
			}
			if needsRootResurvey || b.Reason == string(sandbox.BoundarySubtreeCap) {
				return nil, SurveyBudgetBoundary
			}
			if underDir(rel, b.Path) {
				mapped = b.Path
				remapped = true
			}
		}
		if budgets.DirectoryEntries > 0 {
			if checkedDirs == nil {
				checkedDirs = make(map[string]bool)
			}
			if dir, exceeded := exceededAncestorDir(c.root.Path, mapped, budgets.DirectoryEntries, checkedDirs); exceeded {
				if dir == "." || needsRootResurvey {
					return nil, SurveyBudgetBoundary
				}
				mapped = dir
				remapped = true
			}
		}
		out = append(out, mapped)
	}
	if remapped {
		return collapsePaths(out), ""
	}
	return out, ""
}

// exceededAncestorDir returns the shallowest ancestor of rel whose directory
// listing exceeds limit, or ("", false) when every ancestor stays within cap.
func exceededAncestorDir(rootPath, rel string, limit int, checked map[string]bool) (string, bool) {
	var exceededDir string
	for dir := path.Dir(rel); ; dir = path.Dir(dir) {
		exceeded, seen := checked[dir]
		if !seen {
			exceeded = dirExceedsCap(absPath(rootPath, dir), limit)
			checked[dir] = exceeded
		}
		if exceeded {
			exceededDir = dir
		}
		if dir == "." {
			break
		}
	}
	return exceededDir, exceededDir != ""
}

// dirExceedsCap reports whether the directory at abs holds more than limit
// entries, matching sandbox.SurveyWalk's DirectoryEntries listing bound.
func dirExceedsCap(abs string, limit int) bool {
	if limit <= 0 {
		return false
	}
	f, err := os.Open(abs)
	if err != nil {
		return false
	}
	defer func() { _ = f.Close() }()
	remaining := limit + 1
	for remaining > 0 {
		batch := min(remaining, 256)
		chunk, readErr := f.ReadDir(batch)
		remaining -= len(chunk)
		if remaining <= 0 {
			return true
		}
		if readErr != nil {
			return false
		}
	}
	return false
}

// Nested paths share their ancestor subtree observation.
func collapsePaths(paths []string) []string {
	cleaned := make([]string, 0, len(paths))
	seen := make(map[string]struct{}, len(paths))
	for _, p := range paths {
		p = cleanRelDir(p)
		if _, dup := seen[p]; dup {
			continue
		}
		seen[p] = struct{}{}
		cleaned = append(cleaned, p)
	}
	sort.Strings(cleaned)
	out := make([]string, 0, len(cleaned))
	for _, p := range cleaned {
		if p == "." {
			return []string{"."}
		}
		if len(out) > 0 {
			last := out[len(out)-1]
			if strings.HasPrefix(p, last+"/") {
				continue
			}
		}
		out = append(out, p)
	}
	return out
}
