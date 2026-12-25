package checkpoint

import (
	"bytes"

	"github.com/lycaon/lycaon/internal/layeredfs"
)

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
	var worker, target FileVersion
	if !entry.Deleted && entry.Kind == layeredfs.EntryRegular && entry.Final.SHA256 != "" {
		b, err := pr.cfg.Store.ReadBlob(entry.Final.SHA256)
		if err != nil {
			return nil, err
		}
		worker = FileVersion{Exists: true, Body: b}
	}
	if cur.Kind == layeredfs.EntryRegular {
		b, err := pr.targets.readObservedTarget(cur)
		if err != nil {
			return nil, err
		}
		target = FileVersion{Exists: true, Body: b}
	}
	var outputs [][]byte
	for _, cand := range entry.CandidateBases {
		if cand.Kind == layeredfs.EntryRegular && cand.SHA256 != "" {
			baseBytes, err := pr.cfg.Store.ReadBlob(cand.SHA256)
			if err != nil {
				continue
			}
			merge := MergeFile(FileVersion{Exists: true, Body: baseBytes}, target, worker)
			if merge.Result.Exists && !containsBytesSlice(outputs, merge.Result.Body) {
				outputs = append(outputs, merge.Result.Body)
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
	if (entry.Final.Mode != 0 && cur.Mode.Perm() != entry.Final.Mode.Perm()) || len(entry.Final.Xattrs) > 0 {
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

	worker := FileVersion{Exists: true, Body: workerBytes}
	base, conflict := pr.regularBase(entry, cur)
	if conflict != nil {
		return PlannedChange{}, conflict, false, nil
	}
	var target FileVersion
	switch {
	case cur.Kind == layeredfs.EntryAbsent:
	case cur.Kind != layeredfs.EntryRegular && !base.Exists:
		return PlannedChange{}, newConflict(entry, cur, ConflictAddAddDifference, "target also added path with different content"), false, nil
	case cur.Kind != layeredfs.EntryRegular:
		return PlannedChange{}, newConflict(entry, cur, ConflictTypeMismatch, "target replaced regular file with non-regular entry"), false, nil
	case cur.SHA256 == entry.Final.SHA256:
		target = worker
	case base.Exists && cur.SHA256 == entry.Base.SHA256:
		target = base
	default:
		body, err := pr.targets.readObservedTarget(cur)
		if err != nil {
			return PlannedChange{}, nil, false, err
		}
		target = FileVersion{Exists: true, Body: body}
	}
	merge := MergeFile(base, target, worker)
	if merge.Conflict != "" {
		conflict := newConflict(entry, cur, merge.Conflict, mergeConflictMessages[merge.Conflict])
		conflict.Hunks = merge.Hunks
		return PlannedChange{}, conflict, false, nil
	}
	if !base.Exists && target.Exists && merge.Result.Equal(target) && (entry.Final.Mode == 0 || cur.Mode.Perm() == entry.Final.Mode.Perm()) && len(entry.Final.Xattrs) == 0 {
		return PlannedChange{Path: entry.Path, Action: ActionNoop}, nil, false, nil
	}
	if entry.Final.HardLinkGroup != "" {
		groupPrimary[entry.Final.HardLinkGroup] = entry.Path
	}
	change := PlannedChange{
		Path:          entry.Path,
		Action:        ActionWriteRegular,
		Mode:          entry.Final.Mode,
		MergedBytes:   merge.Result.Body,
		MergedSHA256:  entry.Final.SHA256,
		HardLinkGroup: entry.Final.HardLinkGroup,
		Xattrs:        cloneXattrs(entry.Final.Xattrs),
	}
	merged := !merge.Result.Equal(worker)
	if merged {
		change.MergedSHA256 = sha256Hex(change.MergedBytes)
	}
	return change, nil, merged, nil
}

// mergeConflictMessages say why MergeFile found that a file does not land.
var mergeConflictMessages = map[ConflictKind]string{
	ConflictContentOverlap:   "overlapping changes between source and worker",
	ConflictAddAddDifference: "target also added path with different content",
	ConflictModifyDelete:     "target deleted file modified by worker",
	ConflictNotText:          "both sides changed content that is not text",
	ConflictEncodingChanged:  "the sides store their text in different encodings",
}

// regularBase reads the content that the worker started from.
func (pr *Promoter) regularBase(entry ManifestEntry, cur TargetObservation) (FileVersion, *PromotionConflict) {
	if entry.Base.Kind == layeredfs.EntryAbsent {
		return FileVersion{}, nil
	}
	if entry.Base.Kind != layeredfs.EntryRegular || entry.Base.SHA256 == "" {
		return FileVersion{}, newConflict(entry, cur, ConflictMissingExactBase, "missing exact regular base")
	}
	body, err := pr.cfg.Store.ReadBlob(entry.Base.SHA256)
	if err != nil {
		return FileVersion{}, newConflict(entry, cur, ConflictInvalidBaseDigest, err.Error())
	}
	if int64(len(body)) != entry.Base.Size {
		return FileVersion{}, newConflict(entry, cur, ConflictInvalidBaseDigest, "base size mismatch")
	}
	return FileVersion{Exists: true, Body: body}, nil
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
