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
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/repochange"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/sourcescope"
)

// QuietWait bounds the watcher settle barrier before a watched capture.
// Every reader of the source tree that settles on the watcher uses this.
const QuietWait = 750 * time.Millisecond

type rootCapture struct {
	candidate       *rootCandidate
	plan            deltaPlan
	confirmRequired bool
}

// converge calls onReadStart before it looks at any file.
func (s *Store) converge(ctx context.Context, req Request, onReadStart func()) (Snapshot, error) {
	if !req.Unwatched {
		for _, root := range req.Roots {
			s.watcher.ensure(ctx, root.Path)
		}
	}
	rootRelease, err := s.acquireRootStorage(ctx, req.Roots, true)
	if err != nil {
		return Snapshot{}, err
	}
	defer rootRelease()
	if onReadStart != nil {
		onReadStart()
	}

	started := time.Now()
	if req.Verify == VerifyContentOnLag {
		req = req.forComparison(func(path string) repochange.SettleStatus {
			return s.watcher.settle(ctx, path, deltaQuietWait)
		})
	}
	// Every root is proven at the same moment.
	req.proofs = make(map[string]*treeProof, len(req.Roots))
	for _, root := range req.Roots {
		req.proofs[root.Path] = s.takeProof(root.Path)
	}
	unsettledWait := false
	captures := make([]rootCapture, 0, len(req.Roots))
	defer func() {
		for _, capture := range captures {
			capture.candidate.close(context.WithoutCancel(ctx), s)
		}
	}()
	for _, root := range req.Roots {
		rootReq, plan, unsettled, confirmRequired := req.initialRead(ctx, s, root)
		unsettledWait = unsettledWait || unsettled
		candidate, err := s.candidate(ctx, rootReq, root, plan)
		if err != nil {
			return Snapshot{}, err
		}
		captures = append(captures, rootCapture{candidate: candidate, plan: plan, confirmRequired: confirmRequired})
	}

	req.proofs = nil
	confirmTogether(captures)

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
			case req.Unwatched || capture.confirmRequired || !s.watcher.complete(root.Path):
				// Without the watcher's word the survey proves itself or a second one does.
				if c.surveyed && !c.confirmed {
					confirmReq := req
					if capture.confirmRequired && !req.Verify.checksContent() {
						confirmReq.Verify = VerifyContent
					}
					reads, err := s.confirm(ctx, confirmReq, c)
					if err != nil {
						return Snapshot{}, err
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
						return Snapshot{}, err
					}
				} else if err := s.applyDelta(ctx, req, c, next.paths); err != nil {
					return Snapshot{}, err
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
		if len(c.unstable) > 0 || req.Unwatched || capture.confirmRequired || !s.watcher.complete(c.root.Path) {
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
		return nil, treeError(root.Path, err)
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

// confirmTogether keeps the surveys that proved themselves only when all did:
// the snapshot of several roots is their state at one moment.
func confirmTogether(captures []rootCapture) {
	for _, capture := range captures {
		if capture.candidate.surveyed && !capture.candidate.confirmed {
			for _, other := range captures {
				other.candidate.confirmed = false
			}
			return
		}
	}
}

// survey writes what differs from the last publication of the same roots.
func (s *Store) survey(ctx context.Context, req Request, root Root, phase SurveyPhase, reason SurveyReason) (*rootCandidate, error) {
	base, err := s.latestManifest(ctx, req.Roots, root)
	if err != nil {
		return nil, err
	}
	return s.surveyFrom(ctx, req, root, phase, reason, base)
}

// surveyFrom reuses verified content identities for unchanged files and the
// entries of base.
func (s *Store) surveyFrom(ctx context.Context, req Request, root Root, phase SurveyPhase, reason SurveyReason, base string) (*rootCandidate, error) {
	proof := req.proofs[root.Path]
	if proof == nil {
		proof = s.takeProof(root.Path)
		if len(req.Roots) > 1 {
			proof.fail(proofGapNotAsked)
		}
	}
	if req.Verify == VerifyReread {
		proof.fail(proofGapNotAsked)
	}
	s.deltas.diag.recordSurvey(ctx, req, root, phase, reason)
	if s.onSurvey != nil {
		s.onSurvey(root.Path)
	}
	baseline, err := s.newObserved(ctx, root.Path)
	if err != nil {
		return nil, err
	}
	baseline.proof = proof
	held := s.pins.holdManifests(base)
	kept, err := s.heldBase(ctx, base)
	if err != nil {
		held.release()
		baseline.close()
		return nil, err
	}
	c := &rootCandidate{
		root: root, scope: s.scopeFor(ctx, req, root), baseline: baseline,
		ids:        &identifier{root: root.Path, eager: true},
		boundaries: make(map[string]Boundary), surveyed: true,
		build: newBuildID(), pin: held, kept: kept,
	}
	c.pin.addBuild(c.build)
	files := 0
	folderDone := func(rel, abs string) {
		proof.folderDone(rel, abs)
		if s.onFolder != nil {
			s.onFolder(rel)
		}
	}
	boundaries, err := admittedBelow(ctx, root, c.scope, ".", folderDone, func(ref fileRef) error {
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
		if b.Reason == sandbox.BoundaryUnreadable {
			proof.fail(proofGapUnread)
		}
	}
	c.confirmed = proof.complete()
	// Later delta reads are outside the survey.
	c.baseline.proof = nil
	if err := s.forgetVanished(ctx, c); err != nil {
		c.close(ctx, s)
		return nil, err
	}
	slog.DebugContext(ctx, "source snapshot root surveyed",
		"root", root.Path, "files", files, "boundaries", len(boundaries),
		"verify", string(req.Verify), "reused", c.baseline.hits, "hashed", c.baseline.reads,
		"written", c.written, "proof_gap", string(proof.missing))
	return c, nil
}

func (s *Store) resurvey(ctx context.Context, req Request, c *rootCandidate, phase SurveyPhase, reason SurveyReason) error {
	base := c.base
	if c.built != nil {
		base = c.built.id
	}
	var fresh *rootCandidate
	var err error
	if base == "" {
		fresh, err = s.survey(ctx, req, c.root, phase, reason)
	} else {
		fresh, err = s.surveyFrom(ctx, req, c.root, phase, reason, base)
	}
	if err != nil {
		return err
	}
	old := *c
	*c = *fresh
	old.close(ctx, s)
	return nil
}

// confirm surveys again. Equal surveys prove the tree as it was between them; a
// survey that proves itself needs no equal. It reports new reads or a changed
// manifest otherwise.
func (s *Store) confirm(ctx context.Context, req Request, c *rootCandidate) (int, error) {
	before, err := c.manifest(ctx, s)
	if err != nil {
		return 0, err
	}
	// The earlier build's chunks stay pinned until this candidate closes.
	earlier := s.pins.holdManifests(before.id)
	defer earlier.release()
	if err := s.resurvey(ctx, req, c, SurveyPhaseConfirm, SurveyMomentUnproven); err != nil {
		return 0, err
	}
	if c.confirmed {
		return 0, nil
	}
	after, err := c.manifest(ctx, s)
	if err != nil {
		return 0, err
	}
	if before.id != after.id || c.unstableFiles() {
		return 1, nil
	}
	if req.Verify.checksContent() {
		c.confirmed = true
		return 0, nil
	}
	if c.baseline.reads == 0 {
		c.confirmed = true
	}
	return c.baseline.reads, nil
}

// applyDelta surveys changed subtrees and removes vanished paths.
func (s *Store) applyDelta(ctx context.Context, req Request, c *rootCandidate, paths []string) error {
	resolved, reason, err := resolveDeltaPaths(ctx, s, c, paths)
	if err != nil {
		return err
	}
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
		if err := s.applyPath(ctx, req, c, rel); err != nil {
			return err
		}
	}
	return errors.Join(c.flushStaging(ctx, s), c.baseline.flush(ctx, s))
}

// applyPath replaces what the candidate holds at rel with what is there now.
func (s *Store) applyPath(ctx context.Context, req Request, c *rootCandidate, rel string) error {
	abs := absPath(c.root.Path, rel)
	info, statErr := os.Lstat(abs)
	if err := c.drop(ctx, s, rel); err != nil {
		return err
	}
	switch {
	case fspath.Gone(statErr):
		return nil
	case statErr != nil:
		c.boundaries[rel] = UnreadBoundary(c.root.Path, rel, statErr)
		return nil //nolint:nilerr // the boundary carries the error
	case !c.scope.AdmitPath(rel, info.IsDir()):
		return nil
	}
	if unread, ok := unreadRules(c.root, c.scope, path.Dir(rel)); ok {
		return s.leaveOut(ctx, req, c, unread)
	}
	switch {
	case info.Mode().IsRegular():
		return s.captureInto(ctx, req, c, fileRef{Path: rel, Abs: abs})
	case !info.IsDir():
		return nil
	}
	boundaries, err := admittedUnder(ctx, c.root, c.scope, rel, func(ref fileRef) error {
		return s.captureInto(ctx, req, c, ref)
	})
	var unread *fspath.UnreadError
	switch {
	case errors.As(err, &unread) && unread.Path == abs:
		// The folder was locked, or went away after it was found.
		if !fspath.Gone(unread.Cause) {
			c.boundaries[rel] = UnreadBoundary(c.root.Path, rel, unread.Cause)
		}
	case err != nil:
		return err
	}
	for _, b := range boundaries {
		c.boundaries[b.Path] = b
	}
	return nil
}

// leaveOut puts a folder's boundary in place of everything held below it.
func (s *Store) leaveOut(ctx context.Context, req Request, c *rootCandidate, folder Boundary) error {
	if held, ok := c.boundaries[folder.Path]; ok && held.Reason == folder.Reason {
		return nil
	}
	if folder.Path == "." {
		return s.resurvey(ctx, req, c, SurveyPhaseResurvey, SurveyOverflow)
	}
	if err := c.drop(ctx, s, folder.Path); err != nil {
		return err
	}
	c.boundaries[folder.Path] = folder
	return nil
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
	var unread *fspath.UnreadError
	switch {
	case errors.As(err, &unread):
		// One file nobody may read must not cost the observation of all others.
		c.boundaries[ref.Path] = UnreadBoundary(c.root.Path, ref.Path, unread.Cause)
		return nil
	case errors.Is(err, errVanished), errors.Is(err, errSkipped):
		return nil
	case errors.Is(err, errUnstable):
		c.unstable = append(c.unstable, ref.Path)
		if entry.Path == "" {
			return nil
		}
		// The earlier version keeps a moving file represented.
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

func (s *Store) publishCandidates(ctx context.Context, req Request, captures []rootCapture, quality CaptureQuality, started time.Time) (Snapshot, error) {
	roots := make([]publishedRoot, 0, len(captures))
	// Retained budget boundaries keep the snapshot admission bounded.
	admission := AdmissionScope
	for _, capture := range captures {
		c := capture.candidate
		manifest, err := c.manifest(ctx, s)
		if err != nil {
			return Snapshot{}, err
		}
		root := publishedRoot{root: c.root, manifest: manifest}
		for _, b := range c.boundaries {
			root.boundaries = append(root.boundaries, b)
			if b.Reason == sandbox.BoundaryUnreadable {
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
		return Snapshot{}, err
	}
	snapshot.ComparisonOnly = req.Unwatched && req.Verify == VerifyContentOnLag
	if !req.Unwatched {
		_, storedManifests, err := s.load(ctx, snapshot.ID)
		if err != nil {
			return Snapshot{}, err
		}
		for i, capture := range captures {
			c := capture.candidate
			exact := quality == CaptureExact && !capture.confirmRequired && s.watcher.complete(c.root.Path)
			s.deltas.coveredBy(c.root.Path, storedManifests[i], roots[i].boundaries, c.scope.Identity(), capture.plan.upTo, exact)
		}
	}
	slog.InfoContext(ctx, "source snapshot published",
		"roots_key", snapshot.RootsKey, "snapshot_id", snapshot.ID, "files", snapshot.FileCount,
		"boundaries", len(snapshot.Boundaries), "unobserved", len(snapshot.Unobserved()),
		"quality", string(quality), "admission", string(admission), "duration_ms", time.Since(started).Milliseconds())
	return snapshot, nil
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
