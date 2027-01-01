package checkpoint

import (
	"bytes"
	"errors"
	"log/slog"
	"os"

	"github.com/lycaon/lycaon/internal/layeredfs"
	"github.com/lycaon/lycaon/internal/textfile"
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
) (PlannedChange, *PromotionConflict, bool, error) {
	if origin.Path == entry.Path {
		if leavesLink(entry) || cur.Kind != entry.Kind && leavesFile(entry) {
			return PlannedChange{Path: entry.Path, Action: ActionNoop}, nil, false, nil
		}
		return pr.evaluateEntry(entry, cur)
	}
	from := entry
	from.Base, from.CandidateBases = origin.Base, origin.CandidateBases
	if origin.Base.Kind != entry.Kind {
		if _, conflict, _, err := pr.evaluateDeletion(origin, cur); err != nil || conflict != nil {
			if conflict != nil {
				conflict = newConflict(from, cur, conflict.Kind, conflict.Cause)
			}
			return PlannedChange{}, conflict, false, err
		}
		from, cur = entry, TargetObservation{Path: entry.Path, Kind: layeredfs.EntryAbsent}
	}
	change, conflict, merged, err := pr.evaluateEntry(from, cur)
	if err == nil && conflict == nil && change.Action == ActionNoop {
		change = keptChange(entry)
	}
	return change, conflict, merged, err
}

func (pr *Promoter) evaluateEntry(
	entry ManifestEntry,
	cur TargetObservation,
) (PlannedChange, *PromotionConflict, bool, error) {
	if len(entry.CandidateBases) > 0 {
		return PlannedChange{}, severalBasesConflict(entry, cur), false, nil
	}
	if entry.Base.Kind == "" {
		return PlannedChange{}, newConflict(entry, cur, ConflictMissingExactBase, CauseNoBase), false, nil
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
		return pr.evaluateRegular(entry, cur)
	default:
		return PlannedChange{}, newConflict(entry, cur, ConflictTypeMismatch, CauseUnsupportedKind), false, nil
	}
}

func severalBasesConflict(entry ManifestEntry, cur TargetObservation) *PromotionConflict {
	conf := newConflict(entry, cur, ConflictAmbiguousBase, CauseSeveralBases)
	conf.CandidateBases = append([]layeredfs.BaseCapture(nil), entry.CandidateBases...)
	return conf
}

func (pr *Promoter) evaluateDeletion(
	entry ManifestEntry,
	cur TargetObservation,
) (PlannedChange, *PromotionConflict, bool, error) {
	if cur.Kind == layeredfs.EntryAbsent {
		return PlannedChange{Path: entry.Path, Action: ActionNoop}, nil, false, nil
	}
	if !targetMatchesBase(cur, entry.Base) {
		return PlannedChange{}, newConflict(entry, cur, ConflictModifyDelete, CauseWorkerDeleted), false, nil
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
		return PlannedChange{}, newConflict(entry, cur, ConflictDirectoryReplaced, CauseReplacedFolderGone), false, nil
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
	if _, err := pr.cfg.Store.VerifyBlob(entry.Final.SHA256, -1); err != nil {
		return PlannedChange{}, nil, false, err
	}
	return PlannedChange{
		Path:              entry.Path,
		Action:            ActionReplaceDirWithRegular,
		Mode:              entry.Final.Mode,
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
		return PlannedChange{}, newConflict(entry, cur, ConflictDirectoryReplaced, CauseWorkerFolderOnly), false, nil
	}
	if cur.Mode.Perm() != entry.Final.Mode.Perm() || !sameAttributes(entry.Final.Xattrs, cur.Xattrs) {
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
	change := PlannedChange{
		Path:       entry.Path,
		Action:     ActionSymlink,
		Mode:       entry.Final.Mode,
		LinkTarget: entry.Final.LinkTarget,
	}
	switch {
	case targetMatchesBase(cur, entry.Base):
		return change, nil, false, nil
	case cur.Kind == layeredfs.EntryAbsent:
		if entry.Base.Kind == layeredfs.EntrySymlink {
			return PlannedChange{}, newConflict(entry, cur, ConflictModifyDelete, CauseProjectDeleted), false, nil
		}
		return change, nil, false, nil
	case cur.Kind == layeredfs.EntrySymlink && cur.LinkTarget == entry.Final.LinkTarget:
		return PlannedChange{Path: entry.Path, Action: ActionNoop}, nil, false, nil
	case cur.Kind == layeredfs.EntrySymlink && keepsTarget(entry):
		change.LinkTarget = cur.LinkTarget
		return change, nil, true, nil
	default:
		return PlannedChange{}, newConflict(entry, cur, ConflictTypeMismatch, CauseLinkPlaceChanged), false, nil
	}
}

func (pr *Promoter) evaluateRegular(
	entry ManifestEntry,
	cur TargetObservation,
) (PlannedChange, *PromotionConflict, bool, error) {
	if _, err := pr.cfg.Store.VerifyBlob(entry.Final.SHA256, -1); err != nil {
		return PlannedChange{}, nil, false, err
	}

	if entry.Base.Kind == layeredfs.EntryAbsent {
		if cur.Kind != layeredfs.EntryAbsent {
			if cur.Kind == layeredfs.EntryRegular && cur.SHA256 == entry.Final.SHA256 {
				if entry.Final.HardLinkGroup != "" || cur.Mode.Perm() != entry.Final.Mode.Perm() || !sameAttributes(entry.Final.Xattrs, cur.Xattrs) {
					return PlannedChange{
						Path:          entry.Path,
						Action:        ActionWriteRegular,
						Mode:          entry.Final.Mode,
						MergedSHA256:  entry.Final.SHA256,
						HardLinkGroup: entry.Final.HardLinkGroup,
						Xattrs:        cloneXattrs(entry.Final.Xattrs),
					}, nil, false, nil
				}
				return PlannedChange{Path: entry.Path, Action: ActionNoop}, nil, false, nil
			}
			conflict := newConflict(entry, cur, ConflictAddAddDifference, CauseBothAdded)
			if cur.Kind == layeredfs.EntryRegular {
				base, project, worker, err := pr.mergeInputs(cur, entry)
				if err != nil && !errors.Is(err, textfile.ErrRawTooLarge) {
					return PlannedChange{}, nil, false, err
				}
				if err == nil {
					_, conflict.Sections, _ = MergeVersions(base, project, worker)
				}
			}
			return PlannedChange{}, conflict, false, nil
		}
		return PlannedChange{
			Path:          entry.Path,
			Action:        ActionWriteRegular,
			Mode:          entry.Final.Mode,
			MergedSHA256:  entry.Final.SHA256,
			HardLinkGroup: entry.Final.HardLinkGroup,
			Xattrs:        cloneXattrs(entry.Final.Xattrs),
		}, nil, false, nil
	}

	if entry.Base.Kind != layeredfs.EntryRegular || entry.Base.SHA256 == "" {
		return PlannedChange{}, newConflict(entry, cur, ConflictMissingExactBase, CauseNoBase), false, nil
	}
	// Who changed the content decides, by digest. Only two different changes are
	// joined, and only they need what the worker started from.
	change := PlannedChange{
		Path:          entry.Path,
		Action:        ActionWriteRegular,
		Mode:          entry.Final.Mode,
		MergedSHA256:  entry.Final.SHA256,
		HardLinkGroup: entry.Final.HardLinkGroup,
		Xattrs:        cloneXattrs(entry.Final.Xattrs),
	}
	if cur.Kind == layeredfs.EntryRegular {
		switch {
		case cur.SHA256 == entry.Base.SHA256 || cur.SHA256 == entry.Final.SHA256:
			return change, nil, false, nil
		case entry.Final.SHA256 == entry.Base.SHA256:
			content, err := pr.targets.observedContent(cur)
			change.SetContent(content)
			return change, nil, true, err
		}
	}
	if _, err := pr.cfg.Store.VerifyBlob(entry.Base.SHA256, -1); err != nil {
		slog.Warn("recorded base of a worker change cannot be read", "path", entry.Path.Rel, "err", err)
		return PlannedChange{}, newConflict(entry, cur, ConflictInvalidBaseDigest, CauseBaseUnreadable), false, nil
	}
	if info, err := os.Stat(pr.cfg.Store.BlobPath(entry.Base.SHA256)); err != nil || info.Size() != entry.Base.Size {
		return PlannedChange{}, newConflict(entry, cur, ConflictInvalidBaseDigest, CauseBaseDamaged), false, nil
	}

	if cur.Kind == layeredfs.EntryAbsent {
		return PlannedChange{}, newConflict(entry, cur, ConflictModifyDelete, CauseProjectDeleted), false, nil
	}
	if cur.Kind != layeredfs.EntryRegular {
		return PlannedChange{}, newConflict(entry, cur, ConflictTypeMismatch, CauseProjectNotFile), false, nil
	}

	base, project, worker, err := pr.mergeInputs(cur, entry)
	if errors.Is(err, textfile.ErrRawTooLarge) {
		return PlannedChange{}, newConflict(entry, cur, ConflictContentOverlap, CauseBothChanged), false, nil
	}
	if err != nil {
		return PlannedChange{}, nil, false, err
	}
	mergedBytes, sections, cause := MergeVersions(base, project, worker)
	if cause != "" {
		conflict := newConflict(entry, cur, ConflictContentOverlap, cause)
		conflict.Sections = sections
		return PlannedChange{}, conflict, false, nil
	}
	change.SetContent(HeldContent(mergedBytes))
	return change, nil, true, nil
}

// leavesFile reports that the worker left a file as it was: it wrote the same content again, or
// touched what does not land.
func leavesFile(entry ManifestEntry) bool {
	return !entry.Deleted && len(entry.CandidateBases) == 0 && entry.Kind == layeredfs.EntryRegular && entry.Base.Kind == entry.Kind &&
		entry.Base.SHA256 != "" && entry.Final.SHA256 == entry.Base.SHA256 &&
		entry.Final.Mode.Perm() == entry.Base.Mode.Perm() && sameAttributes(entry.Final.Xattrs, entry.Base.Xattrs)
}

// leavesLink reports that the worker made the same link again.
func leavesLink(entry ManifestEntry) bool {
	return !entry.Deleted && len(entry.CandidateBases) == 0 && keepsTarget(entry)
}

// keepsTarget reports that the worker's link leads where the link it started from leads.
func keepsTarget(entry ManifestEntry) bool {
	return entry.Kind == layeredfs.EntrySymlink && entry.Base.Kind == entry.Kind && entry.Final.LinkTarget == entry.Base.LinkTarget
}

// mergeInputs reads the versions to join, each within MaxMergeBytes. An absent base has no content.
func (pr *Promoter) mergeInputs(cur TargetObservation, entry ManifestEntry) (base, project, worker []byte, err error) {
	if cur.Size > MaxMergeBytes {
		return nil, nil, nil, textfile.ErrRawTooLarge
	}
	if entry.Base.Kind != layeredfs.EntryAbsent {
		if base, err = pr.cfg.Store.ReadBlobLimited(entry.Base.SHA256, MaxMergeBytes); err != nil {
			return nil, nil, nil, err
		}
	}
	if worker, err = pr.cfg.Store.ReadBlobLimited(entry.Final.SHA256, MaxMergeBytes); err != nil {
		return nil, nil, nil, err
	}
	project, err = pr.targets.readObservedTarget(cur)
	return base, project, worker, err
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
