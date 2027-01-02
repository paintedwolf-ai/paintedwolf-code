package checkpoint

import (
	"fmt"
	"maps"
	"slices"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/layeredfs"
)

// landingPreview is what a preview finds out: what lands, what stands in the way, and what the
// project held where it looked.
type landingPreview struct {
	pr      *Promoter
	entries []ManifestEntry
	choices map[layeredfs.QualifiedPath]ConflictResolution
	plan    *targetPlan
	project *projectObserver
	// origins and renamed pair the two spellings of a rename, see respelledEntries.
	origins map[layeredfs.QualifiedPath]ManifestEntry
	renamed map[layeredfs.QualifiedPath]layeredfs.QualifiedPath
	kept    keptChanges
	// removals are the entries by place, for what is in a folder that goes.
	removals places[ManifestEntry]

	evaluated map[layeredfs.QualifiedPath]evaluatedEntry
	observed  map[string]TargetObservation
	warnings  []string
	planned   []PlannedChange
	dropped   []layeredfs.QualifiedPath
	conflicts []PromotionConflict
	verify    bool
}

func (pr *Promoter) previewLanding(m Manifest, choices map[layeredfs.QualifiedPath]ConflictResolution) (*landingPreview, error) {
	plan := newTargetPlan(pr.targets, pr.cfg.ApprovedWritePaths)
	l := &landingPreview{
		pr: pr, entries: m.Entries, choices: choices, plan: plan,
		project:   &projectObserver{targets: pr.targets, now: plan.beforeChanges(), seen: map[layeredfs.QualifiedPath]TargetObservation{}},
		evaluated: make(map[layeredfs.QualifiedPath]evaluatedEntry, len(m.Entries)),
		observed:  make(map[string]TargetObservation, len(m.Entries)),
	}
	for _, seen := range m.SourceObservations {
		cur, err := l.project.observe(seen.Path)
		if err != nil {
			return nil, err
		}
		if cur.Kind != seen.Kind || (seen.SHA256 != "" && cur.SHA256 != seen.SHA256) {
			l.warnings = append(l.warnings, fmt.Sprintf("observed source path %s:%s changed since observation", seen.Path.RootID, seen.Path.Rel))
			l.verify = true
		}
	}
	l.origins, l.renamed = plan.respelledEntries(m.Entries)
	if err := l.keep(); err != nil {
		return nil, err
	}
	for _, entry := range m.Entries {
		if _, renamed := l.renamed[entry.Path]; renamed {
			continue
		}
		if err := l.evaluate(entry); err != nil {
			return nil, err
		}
	}
	for path, resolution := range choices {
		if _, known := l.evaluated[path]; !known && resolution.Choice == ResolutionManualBytes {
			return nil, fmt.Errorf("%w: content for %s, which the checkpoint does not change", ErrInvalidManifest, pathKey(path))
		}
	}
	if err := l.refuseTogether(); err != nil {
		return nil, err
	}
	l.joinHardLinks()
	return l, plan.names.unknown
}

// evaluate decides what one entry lands, or why it does not.
func (l *landingPreview) evaluate(entry ManifestEntry) error {
	origin, respelled := l.origins[entry.Path]
	if !respelled {
		origin = entry
	}
	resolution, resolved, split := entryChoice(l.choices, origin, entry)
	dropped := !split && (l.kept.left[entry.Path] || (resolved && resolution.Choice == ResolutionKeepTarget))
	if dropped {
		l.dropped = append(l.dropped, entry.Path)
		if respelled && origin.Path != entry.Path {
			l.dropped = append(l.dropped, origin.Path)
		}
		l.verify = true
		cur := TargetObservation{Path: entry.Path, Kind: layeredfs.EntryAbsent}
		if originTarget, err := l.project.now.resolve(origin.Path); err == nil &&
			l.project.now.targetDenial(originTarget, false) == confine.LandingTargetAllowed {
			if fresh, err := l.plan.replacesLinkAbove(origin.Path); err == nil && !fresh {
				if observed, err := l.project.observe(origin.Path); err == nil {
					observed.Path = entry.Path
					l.observed[pathKey(entry.Path)] = observed
					cur = observed
				}
			}
		}
		l.evaluated[entry.Path], l.evaluated[origin.Path] = evaluatedEntry{entry, cur}, evaluatedEntry{origin, cur}
		return nil
	}
	if !split {
		mkdirOnly := !respelled && !entry.Deleted && !entry.DirectoryReplaced &&
			entry.Kind == layeredfs.EntryDirectory && resolution.Choice != ResolutionManualBytes
		denial, err := l.entryTargetDenial(entry, origin, respelled, mkdirOnly)
		if err != nil {
			return err
		}
		if denial != confine.LandingTargetAllowed {
			absent := TargetObservation{Path: entry.Path, Kind: layeredfs.EntryAbsent}
			l.evaluated[entry.Path], l.evaluated[origin.Path] = evaluatedEntry{entry, absent}, evaluatedEntry{origin, absent}
			l.conflicts = append(l.conflicts, forbiddenTargetConflict(entry, absent, denial))
			return nil
		}
	}
	cur := TargetObservation{Path: entry.Path, Kind: layeredfs.EntryAbsent}
	fresh, err := l.plan.replacesLinkAbove(origin.Path)
	if err != nil {
		return err
	}
	if !fresh {
		if cur, err = l.project.observe(origin.Path); err != nil {
			return err
		}
		cur.Path = entry.Path
		l.observed[pathKey(entry.Path)] = cur
	}
	l.evaluated[entry.Path], l.evaluated[origin.Path] = evaluatedEntry{entry, cur}, evaluatedEntry{origin, cur}
	switch {
	case split:
		l.conflicts = append(l.conflicts, sharedTargetConflicts([]SharedTarget{{First: origin.Path, Second: entry.Path}}, l.evaluated)...)
		return nil
	case cur.Unreadable:
		conflict := newConflict(entry, cur, ConflictUnreadableTarget, CauseNotPermitted)
		conflict.SupportedResolutions = []ResolutionChoice{ResolutionKeepTarget}
		l.conflicts = append(l.conflicts, *conflict)
		return nil
	}

	raw := entry
	final, overlap := landingMetadata(entry, origin.Base, cur, resolution.Choice)
	entry.Final = final
	var change PlannedChange
	var conflict *PromotionConflict
	// A choice settles what both changed. What the worker left as it was stays the project's.
	sameKind := !entry.Deleted && !entry.DirectoryReplaced && cur.Kind == entry.Kind && origin.Base.Kind == entry.Kind && len(origin.CandidateBases) == 0
	joins := resolution.Choice == ResolutionApplyWorker && sameKind &&
		(entry.Kind == layeredfs.EntrySymlink || entry.Kind == layeredfs.EntryRegular && origin.Base.SHA256 != "")
	if !resolved || joins {
		var merged bool
		change, conflict, merged, err = l.pr.evaluateLanding(entry, origin, cur)
		if err != nil {
			return err
		}
		l.verify = l.verify || merged
	}
	if resolved {
		l.verify = true
		// Text that does not join leaves only the whole version, whatever the worker started from.
		if !joins || conflict != nil {
			change, err = resolvedChange(entry, cur, resolution)
			if err != nil {
				return err
			}
			conflict = nil
		}
	} else if overlap {
		if conflict == nil {
			conflict = newConflict(raw, cur, ConflictContentOverlap, CauseAttributesOverlap)
		} else {
			conflict.AttributesOverlap = true
		}
	}
	if conflict != nil {
		conflict.WorkerFinal = raw.Final
	}
	removes := respelled || removesTree(change.Action)
	if conflict != nil {
		removes = respelled || entry.Deleted || entry.Kind == layeredfs.EntryAbsent || entry.DirectoryReplaced
	}
	if cur.Kind == layeredfs.EntryDirectory && removes {
		refusal, err := l.takeFolder(entry, origin, cur)
		if err != nil {
			return err
		}
		if refusal != nil {
			conflict = refusal
		}
	}
	if conflict != nil {
		l.conflicts = append(l.conflicts, *conflict)
		return nil
	}
	if change.Action != ActionNoop && change.Action != ActionMkdir {
		denial, err := l.entryTargetDenial(entry, origin, respelled, false)
		if err != nil {
			return err
		}
		if denial != confine.LandingTargetAllowed {
			l.conflicts = append(l.conflicts, forbiddenTargetConflict(entry, cur, denial))
			return nil
		}
	}
	switch {
	case respelled:
		return l.land(PlannedChange{Path: origin.Path, Action: ActionDelete}, change)
	case change.Action == ActionNoop && cur.Kind != entry.Kind && !entry.Deleted,
		change.Action == ActionNoop && leavesLink(entry):
		return l.plan.place(change)
	case change.Action == ActionNoop:
		return l.plan.place(keptChange(entry))
	default:
		return l.land(change)
	}
}

func (l *landingPreview) land(changes ...PlannedChange) error {
	for _, change := range changes {
		if err := l.plan.place(change); err != nil {
			return err
		}
		if change.Action != ActionNoop {
			l.planned = append(l.planned, change)
		}
	}
	return nil
}

// takeFolder refuses a change that would take away a folder of the project with something in it that
// is kept or that the result does not delete by name.
func (l *landingPreview) takeFolder(entry, origin ManifestEntry, cur TargetObservation) (*PromotionConflict, error) {
	place, err := l.project.now.locate(origin.Path)
	if err != nil {
		return nil, err
	}
	cause, other := CauseFolderHoldsMore, layeredfs.QualifiedPath{}
	if kept, holds := l.kept.holds.find(l.plan, place); holds {
		cause, other = CauseTakesKeptFolder, kept
	} else {
		observed, err := l.observeRemovedDirectory(origin.Path)
		if err != nil {
			return nil, err
		}
		if observed != nil {
			maps.Copy(l.observed, observed)
			return nil, nil
		}
	}
	conflict := newConflict(entry, cur, ConflictDirectoryReplaced, cause)
	conflict.Other = other
	conflict.SupportedResolutions = []ResolutionChoice{ResolutionKeepTarget}
	return conflict, nil
}

// refuseTogether refuses changes that are possible only one by one: two to one place, one to a place
// that is kept under another name, and one into a folder that is something else.
func (l *landingPreview) refuseTogether() error {
	if shared := l.plan.sharedTargets(); len(shared) > 0 {
		l.refuse(sharedTargetConflicts(shared, l.evaluated)...)
	}
	landing := make(map[layeredfs.QualifiedPath]bool, len(l.planned))
	for _, change := range l.planned {
		landing[change.Path] = true
	}
	var refused []PromotionConflict
	for _, placed := range l.plan.placed {
		if !landing[placed.asked] {
			continue
		}
		at := l.evaluated[placed.asked]
		kept, isKept := l.kept.at.find(l.plan, placed.change.Path)
		_, chosen := l.choices[placed.asked]
		otherSpelling := respells(kept, placed.asked) && l.plan.names.samePlace(l.plan.rooted(kept), l.plan.rooted(placed.asked))
		if isKept && kept != placed.asked && (!chosen || otherSpelling) {
			conflict := newConflict(at.entry, at.current, ConflictSharedTarget, CauseSamePlaceKept)
			conflict.Other = kept
			conflict.SupportedResolutions = []ResolutionChoice{ResolutionKeepTarget, ResolutionApplyWorker}
			refused = append(refused, *conflict)
			continue
		}
		if placed.change.Action == ActionDelete {
			continue
		}
		absent, keptOut, err := l.chosenAbsent(placed.change.Path)
		if err != nil {
			return err
		}
		if keptOut {
			conflict := newConflict(at.entry, at.current, ConflictTypeMismatch, CauseInAbsentFolder)
			conflict.Other = absent
			conflict.SupportedResolutions = []ResolutionChoice{ResolutionKeepTarget}
			refused = append(refused, *conflict)
			continue
		}
		folder, blocked, err := l.plan.blocked(placed.change.Path)
		if err != nil {
			return err
		}
		if blocked && !l.refusedAt(folder) {
			conflict := newConflict(at.entry, at.current, ConflictTypeMismatch, CauseInNoFolder)
			conflict.Other = folder
			conflict.SupportedResolutions = []ResolutionChoice{ResolutionKeepTarget}
			refused = append(refused, *conflict)
		}
	}
	l.refuse(refused...)
	return nil
}

func (l *landingPreview) refuse(conflicts ...PromotionConflict) {
	if len(conflicts) == 0 {
		return
	}
	refused := make(map[layeredfs.QualifiedPath]bool, len(conflicts))
	for _, conflict := range conflicts {
		refused[conflict.Path] = true
	}
	l.conflicts = append(l.conflicts, conflicts...)
	l.planned = slices.DeleteFunc(l.planned, func(change PlannedChange) bool { return refused[change.Path] })
}

func (l *landingPreview) entryTargetDenial(entry, origin ManifestEntry, respelled, allowAncestorMkdir bool) (confine.LandingTargetDenial, error) {
	originTarget, err := l.plan.resolve(origin.Path)
	if err != nil {
		return confine.LandingTargetAllowed, err
	}
	if denial := l.plan.targetDenial(originTarget, allowAncestorMkdir); denial != confine.LandingTargetAllowed {
		return denial, nil
	}
	if respelled {
		entryTarget, err := l.plan.resolve(entry.Path)
		if err != nil {
			return confine.LandingTargetAllowed, err
		}
		if denial := l.plan.targetDenial(entryTarget, false); denial != confine.LandingTargetAllowed {
			return denial, nil
		}
	}
	return confine.LandingTargetAllowed, nil
}

func forbiddenTargetConflict(entry ManifestEntry, cur TargetObservation, denial confine.LandingTargetDenial) PromotionConflict {
	conflict := newConflict(entry, cur, ConflictUnreadableTarget, CauseNotPermitted)
	conflict.DeniedTargetKind = denial
	conflict.SupportedResolutions = []ResolutionChoice{ResolutionKeepTarget}
	return *conflict
}

// refusedAt reports that the choice for a place is still open.
func (l *landingPreview) refusedAt(place layeredfs.QualifiedPath) bool {
	return slices.ContainsFunc(l.conflicts, func(conflict PromotionConflict) bool {
		at, err := l.project.now.resolve(conflict.Path)
		return err == nil && l.plan.names.samePlace(at, place)
	})
}

// projectObserver reads the project as it is now, each place once.
type projectObserver struct {
	targets *promotionTargets
	now     *targetPlan
	seen    map[layeredfs.QualifiedPath]TargetObservation
}

func (project *projectObserver) observe(path layeredfs.QualifiedPath) (TargetObservation, error) {
	target, err := project.now.resolve(path)
	if err != nil {
		return TargetObservation{}, err
	}
	observed, known := project.seen[target]
	if !known {
		if observed, err = project.targets.observeTarget(target); err != nil {
			return TargetObservation{}, err
		}
		if observed.Kind != layeredfs.EntryAbsent {
			if err := project.now.names.refuseUnlisted(target); err != nil {
				return TargetObservation{}, err
			}
		}
		project.seen[target] = observed
	}
	observed.Path = path
	return observed, nil
}

// resolvedChange states what a choice other than keeping the target lands for an entry.
func resolvedChange(entry ManifestEntry, cur TargetObservation, res ConflictResolution) (PlannedChange, error) {
	switch res.Choice {
	case ResolutionApplyWorker:
		if entry.Deleted || entry.Kind == layeredfs.EntryAbsent {
			return PlannedChange{Path: entry.Path, Action: ActionDelete}, nil
		}
		change := keptChange(entry)
		if entry.DirectoryReplaced || (cur.Kind != layeredfs.EntryAbsent && (cur.Kind == layeredfs.EntryDirectory) != (entry.Kind == layeredfs.EntryDirectory)) {
			change = replacingTree(change)
		}
		return change, nil
	case ResolutionManualBytes:
		mode := cur.Mode
		if cur.Kind != layeredfs.EntryRegular {
			mode = 0644
		}
		if entry.Kind == layeredfs.EntryRegular && !entry.Deleted {
			mode = entry.Final.Mode
		}
		change := PlannedChange{
			Path:         entry.Path,
			Action:       ActionWriteRegular,
			Mode:         mode,
			MergedBytes:  append([]byte{}, res.ManualBytes...),
			MergedSHA256: sha256Hex(res.ManualBytes),
			Xattrs:       cloneXattrs(entry.Final.Xattrs),
		}
		if cur.Kind == layeredfs.EntryDirectory {
			change = replacingTree(change)
		}
		return change, nil
	case ResolutionKeepTarget:
	}
	return PlannedChange{}, fmt.Errorf("checkpoint: unsupported resolution choice %q", res.Choice)
}
