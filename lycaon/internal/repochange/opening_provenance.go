package repochange

import "slices"

// OpeningProvenance attests that a resync event represents solely the opening
// of a specific watcher binding at a specific reserved worktree epoch.
// Merging any real resync, overflow, collapse, or unexplained gap clears it.
type OpeningProvenance struct {
	Incarnation uint64
	Epoch       Epoch
}

// Valid reports whether p carries a complete watcher opening identity.
func (p OpeningProvenance) Valid() bool {
	return p.Incarnation != 0 && p.Epoch.BootID != "" && p.Epoch.Value != 0
}

// PureOpening returns the event's opening provenance only when the event is a
// pure watcher opening resync with intact boot, incarnation, and opening-cut
// provenance. Only a watcher opening attaches provenance, and every merge
// with other work clears it, so the provenance itself is the decision input.
func (ev Event) PureOpening() (OpeningProvenance, bool) {
	if ev.Kind != WorktreeChanged || !slices.Equal(ev.Sources(), []Source{SourceWatcher}) || ev.DebounceCollapsed {
		return OpeningProvenance{}, false
	}
	if !ev.Opening.Valid() || ev.EpochBootID == "" || ev.Opening.Epoch.BootID != ev.EpochBootID {
		return OpeningProvenance{}, false
	}
	if len(ev.Changes) != 1 || ev.Changes[0].Path != "." || ev.Changes[0].Kind != WorktreeChangeResync {
		return OpeningProvenance{}, false
	}
	return ev.Opening, true
}
