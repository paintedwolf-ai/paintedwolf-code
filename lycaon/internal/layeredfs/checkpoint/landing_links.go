package checkpoint

import (
	"maps"

	"github.com/lycaon/lycaon/internal/layeredfs"
)

// Each name has been checked against its own base and the project. Only
// existing files and explicit edits contribute a result to the shared inode.
// A new name for that inode must not decide its contents or permissions.
func (l *landingPreview) joinHardLinks() {
	groups := map[string][]int{}
	var order []string
	for i, ch := range l.planned {
		if ch.Action != ActionWriteRegular && ch.Action != ActionReplaceDirWithRegular {
			continue
		}
		group := l.evaluated[ch.Path].entry.Final.HardLinkGroup
		if group == "" {
			continue
		}
		if len(groups[group]) == 0 {
			order = append(order, group)
		}
		groups[group] = append(groups[group], i)
	}
	var conflicts []PromotionConflict
	for _, group := range order {
		names := groups[group]
		result, ok := l.linkResult(names)
		if !ok {
			for _, index := range names {
				at := l.evaluated[l.planned[index].Path]
				conflict := newConflict(at.entry, at.current, ConflictContentOverlap, CauseLinkedFilesDiffer)
				conflicts = append(conflicts, *conflict)
			}
			continue
		}
		first := &l.planned[names[0]]
		result.Path, result.Action, result.HardLinkGroup = first.Path, first.Action, group
		result.DirectoryReplaced = first.DirectoryReplaced
		*first = result
		for _, index := range names[1:] {
			link := &l.planned[index]
			src := result.Path
			link.Action, link.HardLinkGroup, link.HardLinkSource = ActionHardLink, group, &src
			link.Mode, link.Xattrs = result.Mode, result.Xattrs
			link.MergedBytes, link.MergedSHA256, link.Source = nil, "", nil
		}
	}
	l.refuse(conflicts...)
}

func (l *landingPreview) linkResult(names []int) (PlannedChange, bool) {
	result := l.planned[names[0]]
	found, differ, worker := false, false, true
	for _, index := range names {
		ch := l.planned[index]
		at := l.evaluated[ch.Path]
		origin, ok := l.origins[ch.Path]
		if !ok {
			origin = at.entry
		}
		resolution, _, _ := entryChoice(l.choices, origin, at.entry)
		if at.current.Kind != layeredfs.EntryRegular && resolution.Choice != ResolutionManualBytes {
			continue
		}
		worker = worker && resolution.Choice == ResolutionApplyWorker
		if origin.Base.Kind == layeredfs.EntryAbsent && at.current.Kind == layeredfs.EntryRegular && resolution.Choice != ResolutionApplyWorker {
			ch.Mode, ch.Xattrs = at.current.Mode, at.current.Xattrs
		}
		if !found {
			result, found = ch, true
			result.Xattrs = maps.Clone(ch.Xattrs)
			continue
		}
		if !sameOutcome(result, ch) {
			differ = true
			if worker {
				mergeLinkFields(&result, ch, at.entry.Final)
			}
		}
	}
	return result, !differ || worker
}

// Explicit worker choices resolve only the disagreements. Once a field
// differs its value stays at the worker's value for the rest of the group.
func mergeLinkFields(result *PlannedChange, next PlannedChange, worker layeredfs.ChangeFinalAttr) {
	if result.contentSHA256() != next.contentSHA256() {
		result.MergedBytes, result.Source = nil, nil
		result.MergedSHA256 = worker.SHA256
	}
	if result.Mode.Perm() != next.Mode.Perm() {
		result.Mode = worker.Mode
	}
	resolve := func(name string) {
		if sameAttribute(result.Xattrs, next.Xattrs, name) {
			return
		}
		value, ok := worker.Xattrs[name]
		if !ok {
			delete(result.Xattrs, name)
			return
		}
		if result.Xattrs == nil {
			result.Xattrs = make(map[string][]byte)
		}
		result.Xattrs[name] = value
	}
	for name := range result.Xattrs {
		resolve(name)
	}
	for name := range next.Xattrs {
		resolve(name)
	}
}
