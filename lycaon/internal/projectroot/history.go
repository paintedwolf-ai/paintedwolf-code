package projectroot

import (
	"path/filepath"
	"strings"
	"sync"

	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/watchers"
)

// historyLimit bounds the retired roots one project remembers.
const historyLimit = 64

// Retirement says why an attached root no longer answers for its old spelling.
type Retirement string

const (
	// RootDetached means the folder was removed from the project.
	RootDetached Retirement = "removed"
	// RootMoved means the same folder is attached at another path.
	RootMoved Retirement = "moved"
	// RootRenamed means the same folder now carries another label.
	RootRenamed Retirement = "renamed"
)

// Retired is one root spelling a project change retired. Successor is the
// same root after a move or rename; a removed root has none.
type Retired struct {
	Root       RootRef
	Reason     Retirement
	Successor  RootRef
	Generation int
}

// RootRename is one kept root whose model-visible label or variable changed. A
// rename that arrived together with a host path move is still a rename: the
// model addresses folders by variable and label, never by host path.
type RootRename struct {
	ID          string
	OldLabel    string
	NewLabel    string
	OldVariable string
	NewVariable string
}

// RootChange is one advance of a project's attachment generation, as the
// difference between the roots before and after it.
type RootChange struct {
	Generation int
	Added      []RootRef
	Retired    []Retired
	Renamed    []RootRename
	// Primary is the new primary root when a kept root took that role.
	Primary RootRef
}

// Empty reports a change with nothing to announce.
func (c RootChange) Empty() bool {
	return len(c.Added) == 0 && len(c.Retired) == 0 && c.Primary.ID == ""
}

// ModelVisible reports whether the change alters the (id, label) root set
// the model addresses folders by. A host path move under an unchanged ID and
// label is not model-visible: the model never sees host paths, and every
// @label it knows still resolves.
func (c RootChange) ModelVisible() bool {
	if len(c.Added) > 0 || len(c.Renamed) > 0 || c.Primary.ID != "" {
		return true
	}
	for _, r := range c.Retired {
		if r.Reason == RootDetached {
			return true
		}
	}
	return false
}

// History is the engine's record of root attachment changes per project.
// Attachment handlers record every change; tool contexts capture the
// generation they were built at, so later effects and stale spellings are
// decided from these facts rather than from path text. Nothing persists.
type History struct {
	mu       sync.Mutex
	projects map[string]*projectHistory
}

type projectHistory struct {
	generation int
	retired    []Retired
	watchers   watchers.Set
}

// HistoryView is one project's generation and retired spellings at capture.
type HistoryView struct {
	history    *History
	projectID  string
	Generation int
}

// Record advances projectID's generation when before and after differ and
// returns the change; an unchanged set returns false. A nil History reports
// the change without recording it.
func (h *History) Record(projectID string, before, after []RootRef) (RootChange, bool) {
	change := DiffRoots(before, after)
	changed := !change.Empty()
	if h == nil || strings.TrimSpace(projectID) == "" || !changed {
		return change, changed
	}
	h.mu.Lock()
	project := h.projectLocked(projectID)
	project.generation++
	change.Generation = project.generation
	for i := range change.Retired {
		change.Retired[i].Generation = project.generation
	}
	project.retired = append(project.retired, change.Retired...)
	if extra := len(project.retired) - historyLimit; extra > 0 {
		project.retired = append([]Retired(nil), project.retired[extra:]...)
	}
	h.mu.Unlock()
	if len(change.Retired) > 0 {
		project.watchers.Announce()
	}
	return change, true
}

func (h *History) projectLocked(projectID string) *projectHistory {
	if h.projects == nil {
		h.projects = map[string]*projectHistory{}
	}
	project := h.projects[projectID]
	if project == nil {
		project = &projectHistory{}
		h.projects[projectID] = project
	}
	return project
}

// View captures projectID's current generation.
func (h *History) View(projectID string) HistoryView {
	view := HistoryView{history: h, projectID: projectID}
	if h == nil {
		return view
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if project := h.projects[projectID]; project != nil {
		view.Generation = project.generation
	}
	return view
}

// Watch calls fn whenever a root of this view's project is retired, before the
// change that retires it returns.
func (v HistoryView) Watch(fn func()) (stop func()) {
	if v.history == nil || strings.TrimSpace(v.projectID) == "" {
		return func() {}
	}
	v.history.mu.Lock()
	project := v.history.projectLocked(v.projectID)
	v.history.mu.Unlock()
	return project.watchers.Watch(fn)
}

// retired returns the retirements recorded after generation since.
func (v HistoryView) retired(since int) []Retired {
	if v.history == nil {
		return nil
	}
	v.history.mu.Lock()
	defer v.history.mu.Unlock()
	project := v.history.projects[v.projectID]
	if project == nil {
		return nil
	}
	var out []Retired
	for _, r := range project.retired {
		if r.Generation > since {
			out = append(out, r)
		}
	}
	return out
}

// RetiredVariables returns the set of folder variable names retired in
// projectID during this engine run. A path-only move keeps its variable name
// and is not included. Returns nil when history is nil or no names are retired.
func (h *History) RetiredVariables(projectID string) map[string]struct{} {
	if h == nil || strings.TrimSpace(projectID) == "" {
		return nil
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	project := h.projects[projectID]
	if project == nil || len(project.retired) == 0 {
		return nil
	}
	var out map[string]struct{}
	for _, r := range project.retired {
		if !variableRetired(r) {
			continue
		}
		if out == nil {
			out = make(map[string]struct{})
		}
		out[r.Root.Variable] = struct{}{}
	}
	return out
}

// RetiredVariables returns the set of folder variable names retired in this
// view's project during this engine run.
func (v HistoryView) RetiredVariables() map[string]struct{} {
	return v.history.RetiredVariables(v.projectID)
}

// StaleVariable reports the latest retirement of a folder variable name that no
// current attached root carries. Variable names compare case-sensitively, as
// shell variables do. Virtual session areas (scratch, output) are never stale.
func (v HistoryView) StaleVariable(current []RootRef, name string) (Retired, bool) {
	if name == "" || name == VirtualScratchLabel || name == VirtualOutputLabel {
		return Retired{}, false
	}
	for _, r := range current {
		if !r.Outside && r.Variable == name {
			return Retired{}, false
		}
	}
	retired := v.retired(0)
	for i := len(retired) - 1; i >= 0; i-- {
		if !variableRetired(retired[i]) {
			continue
		}
		if retired[i].Root.Variable == name {
			return retired[i], true
		}
	}
	return Retired{}, false
}

func variableRetired(r Retired) bool {
	if r.Root.Variable == "" {
		return false
	}
	if r.Reason == RootMoved && r.Root.Variable == r.Successor.Variable {
		return false
	}
	return true
}

// StaleLabel reports the latest retirement of a label no current root
// carries. Labels compare case-insensitively, as attached labels do.
func (v HistoryView) StaleLabel(current []RootRef, label string) (Retired, bool) {
	if _, err := rootByLabel(current, label); err == nil {
		return Retired{}, false
	}
	retired := v.retired(0)
	for i := len(retired) - 1; i >= 0; i-- {
		if strings.EqualFold(retired[i].Root.Label, label) {
			return retired[i], true
		}
	}
	return Retired{}, false
}

// StalePath reports the latest retirement of a root path that contains abs
// when no current root does. Paths compare in canonical form.
func (v HistoryView) StalePath(current []RootRef, abs string) (Retired, bool) {
	if !filepath.IsAbs(abs) {
		return Retired{}, false
	}
	if _, _, err := rootForAbsolute(current, filepath.Clean(abs)); err == nil {
		return Retired{}, false
	}
	canonical := fspath.CanonicalPath(abs)
	retired := v.retired(0)
	for i := len(retired) - 1; i >= 0; i-- {
		r := retired[i]
		if r.Reason == RootRenamed {
			continue
		}
		if under(filepath.Clean(abs), filepath.Clean(r.Root.Path)) || under(canonical, fspath.CanonicalPath(r.Root.Path)) {
			return r, true
		}
	}
	return Retired{}, false
}

// RetiredSince reports a removal or move of root recorded after this view's
// generation: effects under its old path no longer have attachment authority.
// A rename keeps the path, so it never retires effect authority.
func (v HistoryView) RetiredSince(root RootRef) (Retired, bool) {
	for _, r := range v.retired(v.Generation) {
		if r.Reason != RootRenamed && r.Root.ID == root.ID && filepath.Clean(r.Root.Path) == filepath.Clean(root.Path) {
			return r, true
		}
	}
	return Retired{}, false
}

func under(path, root string) bool {
	if path == "" || root == "" {
		return false
	}
	rel, err := filepath.Rel(root, path)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// DiffRoots compares root sets by identity: a new ID is added, a missing ID
// is removed, and a kept ID with another path or label is moved or renamed.
// A kept ID whose label changed is also reported in Renamed, including when
// the change arrived together with a host path move.
func DiffRoots(before, after []RootRef) RootChange {
	var change RootChange
	previous := make(map[string]RootRef, len(before))
	for _, r := range before {
		previous[r.ID] = r
	}
	kept := make(map[string]bool, len(after))
	for _, r := range after {
		old, ok := previous[r.ID]
		kept[r.ID] = ok
		switch {
		case !ok:
			change.Added = append(change.Added, r)
		case filepath.Clean(old.Path) != filepath.Clean(r.Path):
			change.Retired = append(change.Retired, Retired{Root: old, Reason: RootMoved, Successor: r})
			if old.Label != r.Label || old.Variable != r.Variable {
				change.Renamed = append(change.Renamed, RootRename{
					ID:          r.ID,
					OldLabel:    old.Label,
					NewLabel:    r.Label,
					OldVariable: old.Variable,
					NewVariable: r.Variable,
				})
			}
		case old.Label != r.Label || old.Variable != r.Variable:
			change.Retired = append(change.Retired, Retired{Root: old, Reason: RootRenamed, Successor: r})
			change.Renamed = append(change.Renamed, RootRename{
				ID:          r.ID,
				OldLabel:    old.Label,
				NewLabel:    r.Label,
				OldVariable: old.Variable,
				NewVariable: r.Variable,
			})
		}
	}
	for _, r := range before {
		if !kept[r.ID] {
			change.Retired = append(change.Retired, Retired{Root: r, Reason: RootDetached})
		}
	}
	oldPrimary, oldErr := PrimaryRoot(before)
	newPrimary, newErr := PrimaryRoot(after)
	if oldErr == nil && newErr == nil && oldPrimary.ID != newPrimary.ID {
		change.Primary = newPrimary
	}
	return change
}
