package checkpoint

import (
	"bytes"

	"github.com/lycaon/lycaon/internal/layeredfs"
)

const overlapMessage = "overlapping changes between source and worker"

// respelledEntries pairs each entry with the deletion of the same place under another spelling, by
// the entry's path, and names those deletions. Together they are a rename that only a volume that
// takes the spellings for one name sees.
func (p *targetPlan) respelledEntries(entries []ManifestEntry) (origins map[layeredfs.QualifiedPath]ManifestEntry, renamed map[layeredfs.QualifiedPath]layeredfs.QualifiedPath) {
	origins, renamed = map[layeredfs.QualifiedPath]ManifestEntry{}, map[layeredfs.QualifiedPath]layeredfs.QualifiedPath{}
	live := places[layeredfs.QualifiedPath]{}
	for _, entry := range entries {
		if !entry.Deleted && entry.Kind != layeredfs.EntryAbsent {
			live.set(p, entry.Path, entry.Path)
		}
	}
	for _, entry := range entries {
		if !entry.Deleted && entry.Kind != layeredfs.EntryAbsent {
			continue
		}
		now, known := live.find(p, entry.Path)
		if !known || !respells(entry.Path, now) {
			continue
		}
		renamed[entry.Path] = now
		// A spelling that the worker used only in between has nothing in the project.
		if entry.Base.Kind != layeredfs.EntryAbsent {
			origins[now] = entry
		}
	}
	return origins, renamed
}

// entryChoice is the choice made for an entry, by its own path or by its old spelling. The two are
// one change, so split means that two different choices are made for it.
func entryChoice(choices map[layeredfs.QualifiedPath]ConflictResolution, origin, entry ManifestEntry) (choice ConflictResolution, made, split bool) {
	choice, made = choices[entry.Path]
	if origin.Path == entry.Path {
		return choice, made, false
	}
	old, known := choices[origin.Path]
	switch {
	case !known:
		return choice, made, made && choice.Choice == ResolutionKeepTarget
	case !made:
		return old, true, old.Choice == ResolutionKeepTarget
	default:
		return choice, true, old.Choice != choice.Choice || !bytes.Equal(old.ManualBytes, choice.ManualBytes)
	}
}

// evaluateLanding evaluates an entry against the base of its origin: the entry itself, or the
// deletion of its old spelling.
func (pr *Promoter) evaluateLanding(
	entry, origin ManifestEntry,
	cur TargetObservation,
	groupPrimary map[string]layeredfs.QualifiedPath,
) (PlannedChange, *PromotionConflict, bool, error) {
	if origin.Path == entry.Path {
		return pr.evaluateEntry(entry, cur, groupPrimary)
	}
	from := entry
	from.Base, from.CandidateBases = origin.Base, origin.CandidateBases
	if origin.Base.Kind != entry.Kind {
		if _, conflict, _, err := pr.evaluateDeletion(origin, cur); err != nil || conflict != nil {
			if conflict != nil {
				conflict = newConflict(from, cur, conflict.Kind, conflict.Message)
			}
			return PlannedChange{}, conflict, false, err
		}
		from, cur = entry, TargetObservation{Path: entry.Path, Kind: layeredfs.EntryAbsent}
	}
	change, conflict, merged, err := pr.evaluateEntry(from, cur, groupPrimary)
	if err == nil && conflict == nil && change.Action == ActionNoop {
		change = keptChange(entry)
	}
	return change, conflict, merged, err
}

func (pr *Promoter) evaluateEntry(
	entry ManifestEntry,
	cur TargetObservation,
	groupPrimary map[string]layeredfs.QualifiedPath,
) (PlannedChange, *PromotionConflict, bool, error) {
	if len(entry.CandidateBases) > 0 {
		conf, err := pr.evaluateAmbiguousCandidates(entry, cur)
		return PlannedChange{}, conf, false, err
	}
	if entry.Base.Kind == "" {
		return PlannedChange{}, newConflict(entry, cur, ConflictMissingExactBase, "missing exact base provenance"), false, nil
	}
	if entry.Deleted || entry.Kind == layeredfs.EntryAbsent {
		return pr.evaluateDeletion(entry, cur)
	}
	if entry.DirectoryReplaced {
		return pr.evaluateDirReplacement(entry, cur)
	}
	switch entry.Kind {
	case layeredfs.EntryDirectory:
		return pr.evaluateDirectory(entry, cur)
	case layeredfs.EntrySymlink:
		return pr.evaluateSymlink(entry, cur)
	case layeredfs.EntryRegular:
		return pr.evaluateRegular(entry, cur, groupPrimary)
	default:
		return PlannedChange{}, newConflict(entry, cur, ConflictTypeMismatch, "unsupported entry kind"), false, nil
	}
}

func (pr *Promoter) evaluateAmbiguousCandidates(
	entry ManifestEntry,
	cur TargetObservation,
) (*PromotionConflict, error) {
	var workerBytes, targetBytes []byte
	if !entry.Deleted && entry.Kind == layeredfs.EntryRegular && entry.Final.SHA256 != "" {
		b, err := pr.cfg.Store.ReadBlob(entry.Final.SHA256)
		if err != nil {
			return nil, err
		}
		workerBytes = b
	}
	if cur.Kind == layeredfs.EntryRegular {
		b, err := pr.targets.readObservedTarget(cur)
		if err != nil {
			return nil, err
		}
		targetBytes = b
	}
	var outputs [][]byte
	for _, cand := range entry.CandidateBases {
		if cand.Kind == layeredfs.EntryRegular && cand.SHA256 != "" {
			baseBytes, err := pr.cfg.Store.ReadBlob(cand.SHA256)
			if err != nil {
				continue
			}
			if merged, ok := ThreeWayMergeLines(baseBytes, targetBytes, workerBytes); ok {
				if !containsBytesSlice(outputs, merged) {
					outputs = append(outputs, merged)
				}
			}
		}
	}
	conf := newConflict(entry, cur, ConflictAmbiguousBase, "exact base provenance unavailable; candidate bases produce ambiguous merge")
	conf.CandidateBases = append([]layeredfs.BaseCapture(nil), entry.CandidateBases...)
	conf.AmbiguousOutputs = outputs
	return conf, nil
}

func (pr *Promoter) evaluateDeletion(
	entry ManifestEntry,
	cur TargetObservation,
) (PlannedChange, *PromotionConflict, bool, error) {
	if cur.Kind == layeredfs.EntryAbsent {
		return PlannedChange{Path: entry.Path, Action: ActionNoop}, nil, false, nil
	}
	if !targetMatchesBase(cur, entry.Base) {
		return PlannedChange{}, newConflict(entry, cur, ConflictModifyDelete, "target modified while worker deleted path"), false, nil
	}
	return PlannedChange{
		Path:              entry.Path,
		Action:            ActionDelete,
		DirectoryReplaced: entry.DirectoryReplaced,
	}, nil, false, nil
}

func (pr *Promoter) evaluateDirReplacement(
	entry ManifestEntry,
	cur TargetObservation,
) (PlannedChange, *PromotionConflict, bool, error) {
	if !targetMatchesBase(cur, entry.Base) {
		return PlannedChange{}, newConflict(entry, cur, ConflictDirectoryReplaced, "target changed across directory replacement"), false, nil
	}
	if entry.Kind == layeredfs.EntryDirectory {
		return PlannedChange{
			Path:              entry.Path,
			Action:            ActionReplaceWithDirectory,
			Mode:              entry.Final.Mode,
			Xattrs:            cloneXattrs(entry.Final.Xattrs),
			DirectoryReplaced: true,
		}, nil, false, nil
	}
	if entry.Kind == layeredfs.EntrySymlink {
		return PlannedChange{Path: entry.Path, Action: ActionSymlink, LinkTarget: entry.Final.LinkTarget, DirectoryReplaced: true}, nil, false, nil
	}
	workerBytes, err := pr.cfg.Store.ReadBlob(entry.Final.SHA256)
	if err != nil {
		return PlannedChange{}, nil, false, err
	}
	return PlannedChange{
		Path:              entry.Path,
		Action:            ActionReplaceDirWithRegular,
		Mode:              entry.Final.Mode,
		MergedBytes:       workerBytes,
		MergedSHA256:      entry.Final.SHA256,
		Xattrs:            cloneXattrs(entry.Final.Xattrs),
		DirectoryReplaced: true,
	}, nil, false, nil
}

func (pr *Promoter) evaluateDirectory(
	entry ManifestEntry,
	cur TargetObservation,
) (PlannedChange, *PromotionConflict, bool, error) {
	if cur.Kind == layeredfs.EntryAbsent {
		return PlannedChange{
			Path:   entry.Path,
			Action: ActionMkdir,
			Mode:   entry.Final.Mode,
			Xattrs: cloneXattrs(entry.Final.Xattrs),
		}, nil, false, nil
	}
	if cur.Kind != layeredfs.EntryDirectory {
		return PlannedChange{}, newConflict(entry, cur, ConflictDirectoryReplaced, "target is not a directory"), false, nil
	}
	if (entry.Final.Mode != 0 && cur.Mode.Perm() != entry.Final.Mode.Perm()) || !sameAttributes(entry.Final.Xattrs, cur.Xattrs) {
		return PlannedChange{
			Path:   entry.Path,
			Action: ActionMkdir,
			Mode:   entry.Final.Mode,
			Xattrs: cloneXattrs(entry.Final.Xattrs),
		}, nil, false, nil
	}
	return PlannedChange{Path: entry.Path, Action: ActionNoop}, nil, false, nil
}

func (pr *Promoter) evaluateSymlink(
	entry ManifestEntry,
	cur TargetObservation,
) (PlannedChange, *PromotionConflict, bool, error) {
	if cur.Kind != layeredfs.EntryAbsent && !targetMatchesBase(cur, entry.Base) {
		if cur.Kind == layeredfs.EntrySymlink && cur.LinkTarget == entry.Final.LinkTarget {
			return PlannedChange{Path: entry.Path, Action: ActionNoop}, nil, false, nil
		}
		return PlannedChange{}, newConflict(entry, cur, ConflictTypeMismatch, "symlink target diverged"), false, nil
	}
	return PlannedChange{
		Path:       entry.Path,
		Action:     ActionSymlink,
		Mode:       entry.Final.Mode,
		LinkTarget: entry.Final.LinkTarget,
	}, nil, false, nil
}

func (pr *Promoter) evaluateRegular(
	entry ManifestEntry,
	cur TargetObservation,
	groupPrimary map[string]layeredfs.QualifiedPath,
) (PlannedChange, *PromotionConflict, bool, error) {
	workerBytes, err := pr.cfg.Store.ReadBlob(entry.Final.SHA256)
	if err != nil {
		return PlannedChange{}, nil, false, err
	}

	if entry.Final.HardLinkGroup != "" {
		if primary, exists := groupPrimary[entry.Final.HardLinkGroup]; exists {
			if !targetMatchesBase(cur, entry.Base) {
				return PlannedChange{}, newConflict(entry, cur, ConflictContentOverlap, "hard-link destination modified in target"), false, nil
			}
			srcCopy := primary
			return PlannedChange{
				Path:           entry.Path,
				Action:         ActionHardLink,
				Mode:           entry.Final.Mode,
				HardLinkGroup:  entry.Final.HardLinkGroup,
				HardLinkSource: &srcCopy,
			}, nil, false, nil
		}
	}

	if entry.Base.Kind == layeredfs.EntryAbsent {
		if cur.Kind != layeredfs.EntryAbsent {
			if cur.Kind == layeredfs.EntryRegular && cur.SHA256 == entry.Final.SHA256 {
				if (entry.Final.Mode != 0 && cur.Mode.Perm() != entry.Final.Mode.Perm()) || !sameAttributes(entry.Final.Xattrs, cur.Xattrs) {
					return PlannedChange{
						Path:          entry.Path,
						Action:        ActionWriteRegular,
						Mode:          entry.Final.Mode,
						MergedBytes:   workerBytes,
						MergedSHA256:  entry.Final.SHA256,
						HardLinkGroup: entry.Final.HardLinkGroup,
						Xattrs:        cloneXattrs(entry.Final.Xattrs),
					}, nil, false, nil
				}
				return PlannedChange{Path: entry.Path, Action: ActionNoop}, nil, false, nil
			}
			return PlannedChange{}, newConflict(entry, cur, ConflictAddAddDifference, "target also added path with different content"), false, nil
		}
		if entry.Final.HardLinkGroup != "" {
			groupPrimary[entry.Final.HardLinkGroup] = entry.Path
		}
		return PlannedChange{
			Path:          entry.Path,
			Action:        ActionWriteRegular,
			Mode:          entry.Final.Mode,
			MergedBytes:   workerBytes,
			MergedSHA256:  entry.Final.SHA256,
			HardLinkGroup: entry.Final.HardLinkGroup,
			Xattrs:        cloneXattrs(entry.Final.Xattrs),
		}, nil, false, nil
	}

	if entry.Base.Kind != layeredfs.EntryRegular || entry.Base.SHA256 == "" {
		return PlannedChange{}, newConflict(entry, cur, ConflictMissingExactBase, "missing exact regular base"), false, nil
	}
	baseBytes, bErr := pr.cfg.Store.ReadBlob(entry.Base.SHA256)
	if bErr != nil {
		return PlannedChange{}, newConflict(entry, cur, ConflictInvalidBaseDigest, bErr.Error()), false, nil
	}
	if int64(len(baseBytes)) != entry.Base.Size {
		return PlannedChange{}, newConflict(entry, cur, ConflictInvalidBaseDigest, "base size mismatch"), false, nil
	}

	if cur.Kind == layeredfs.EntryAbsent {
		return PlannedChange{}, newConflict(entry, cur, ConflictModifyDelete, "target deleted file modified by worker"), false, nil
	}
	if cur.Kind != layeredfs.EntryRegular {
		return PlannedChange{}, newConflict(entry, cur, ConflictTypeMismatch, "target replaced regular file with non-regular entry"), false, nil
	}

	if cur.SHA256 == entry.Base.SHA256 || cur.SHA256 == entry.Final.SHA256 {
		if entry.Final.HardLinkGroup != "" {
			groupPrimary[entry.Final.HardLinkGroup] = entry.Path
		}
		return PlannedChange{
			Path:          entry.Path,
			Action:        ActionWriteRegular,
			Mode:          entry.Final.Mode,
			MergedBytes:   workerBytes,
			MergedSHA256:  entry.Final.SHA256,
			HardLinkGroup: entry.Final.HardLinkGroup,
			Xattrs:        cloneXattrs(entry.Final.Xattrs),
		}, nil, false, nil
	}

	targetBytes, err := pr.targets.readObservedTarget(cur)
	if err != nil {
		return PlannedChange{}, nil, false, err
	}
	mergedBytes, ok := ThreeWayMergeLines(baseBytes, targetBytes, workerBytes)
	if !ok {
		return PlannedChange{}, newConflict(entry, cur, ConflictContentOverlap, overlapMessage), false, nil
	}
	if entry.Final.HardLinkGroup != "" {
		groupPrimary[entry.Final.HardLinkGroup] = entry.Path
	}
	return PlannedChange{
		Path:          entry.Path,
		Action:        ActionWriteRegular,
		Mode:          entry.Final.Mode,
		MergedBytes:   mergedBytes,
		MergedSHA256:  sha256Hex(mergedBytes),
		HardLinkGroup: entry.Final.HardLinkGroup,
		Xattrs:        cloneXattrs(entry.Final.Xattrs),
	}, nil, true, nil
}

// keptChange states what an entry leaves at its target when the target already has it.
func keptChange(entry ManifestEntry) PlannedChange {
	change := PlannedChange{Path: entry.Path, Action: ActionNoop, Mode: entry.Final.Mode, Xattrs: cloneXattrs(entry.Final.Xattrs)}
	if entry.Deleted {
		return change
	}
	switch entry.Kind {
	case layeredfs.EntryDirectory:
		change.Action = ActionMkdir
	case layeredfs.EntryRegular:
		change.Action, change.MergedSHA256 = ActionWriteRegular, entry.Final.SHA256
	case layeredfs.EntrySymlink:
		change.Action, change.LinkTarget = ActionSymlink, entry.Final.LinkTarget
	case layeredfs.EntryAbsent, layeredfs.EntryFIFO, layeredfs.EntrySocket:
	}
	return change
}
