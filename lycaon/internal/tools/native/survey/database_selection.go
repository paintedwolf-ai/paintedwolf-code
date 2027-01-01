package survey

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/filekind"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/sourcecatalog"
	"github.com/lycaon/lycaon/internal/sourcegraph/graph"
	"github.com/lycaon/lycaon/internal/sourcegraph/relation"
	"github.com/lycaon/lycaon/internal/sourcescope"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
)

// scanSelection is what a query asks for: every listed file, exact paths, or a
// path prefix. A listing leaves out hidden and ignored entries and files
// without a stated language. Whatever a selection spells out is not left out.
type scanSelection struct {
	exact  map[string]bool // true for a selected path, false for a directory above one
	prefix string
	// unlisted is set when the selection spells out an entry that a listing
	// leaves out.
	unlisted bool
	// ignored is set when it spells out an ignored directory, and so asks for
	// the files that are ignored with it.
	ignored bool
	// refused is set when it spells out an entry that may not be read.
	refused bool
}

func selectPaths(names []string) scanSelection {
	exact := make(map[string]bool, len(names))
	for _, name := range names {
		exact[name] = true
		for dir := path.Dir(name); dir != "."; dir = path.Dir(dir) {
			if _, seen := exact[dir]; seen {
				break
			}
			exact[dir] = false
		}
	}
	return scanSelection{exact: exact}
}

// spells reports whether the selection contains name itself or a path below it.
func (s scanSelection) spells(name string) bool {
	if _, ok := s.exact[name]; ok {
		return true
	}
	rest, ok := strings.CutPrefix(s.prefix, name)
	return ok && (rest == "" || rest[0] == '/')
}

// names reports whether the selection is exactly this path.
func (s scanSelection) names(name string) bool { return s.exact[name] || s.prefix == name }

// key identifies a prefix listing. Case matters only in what is spelled out.
func (s scanSelection) key() string {
	if s.unlisted || s.refused {
		return "\x00" + s.prefix
	}
	return relation.FoldCase(s.prefix)
}

// acceptsEntry reports whether an entry lies on the way to what is selected. A
// symbolic link can stand for a directory.
func (s scanSelection) acceptsEntry(e sourcecatalog.Entry) bool {
	above := e.IsDir || e.IsSymlink
	if len(s.exact) != 0 {
		named, onPath := s.exact[e.Path]
		return onPath && (named || above)
	}
	if s.prefix != "" {
		return above && relation.OnWayToPrefix(e.Path, s.prefix) || !e.IsDir && relation.MatchesPrefix(e.Path, s.prefix)
	}
	return true
}

func (s scanSelection) acceptsFile(name string) bool {
	return s.acceptsEntry(sourcecatalog.Entry{Path: name})
}

// resolve compares what the selection spells out with the ordinary listing.
func (v *DatabaseView) resolve(sel scanSelection) scanSelection {
	directory := func(name string) {
		sel.unlisted = sel.unlisted || !v.admits(scanSelection{}, name, true)
		sel.ignored = sel.ignored || v.ignored.Exclusion(name, true) == sourcescope.ReasonIgnored
		sel.refused = sel.refused || !v.readable(name, true)
	}
	for name, selected := range sel.exact {
		if !selected {
			directory(name)
			continue
		}
		sel.unlisted = sel.unlisted || !v.admits(scanSelection{}, name, false)
		sel.refused = sel.refused || !v.readable(name, false)
	}
	for i, r := range sel.prefix {
		if r == '/' {
			directory(sel.prefix[:i])
		}
	}
	if last := sel.prefix; last != "" && !strings.HasSuffix(last, "/") {
		sel.unlisted = sel.unlisted || !v.admits(scanSelection{}, last, false) || !v.admits(scanSelection{}, last, true)
		sel.refused = sel.refused || !v.readable(last, false) && !v.readable(last, true)
	}
	return sel
}

func (v *DatabaseView) readable(name string, dir bool) bool {
	return fs.ValidPath(name) && name != "." && !strings.Contains(name, "\\") && (v.Scope.Filter == nil || v.Scope.Filter(name, dir))
}

// admits is the rule for which entries a selection may see. It assumes the
// parent directory was admitted, as in a walk that prunes refused directories.
func (v *DatabaseView) admits(sel scanSelection, name string, dir bool) bool {
	if !v.readable(name, dir) {
		return false
	}
	spelled := sel.spells(name)
	if sandbox.IsHiddenName(path.Base(name)) && !spelled {
		return false
	}
	switch v.ignored.Exclusion(name, dir) {
	case "":
		return true
	case sourcescope.ReasonIgnored:
		return spelled || sel.ignored
	default:
		return false
	}
}

// admitsPath applies admits to a file met outside a walk and to each of its
// parent directories.
func (v *DatabaseView) admitsPath(sel scanSelection, name string) bool {
	for i, r := range name {
		if r == '/' && !v.admits(sel, name[:i], true) {
			return false
		}
	}
	return v.admits(sel, name, false)
}

func (v *DatabaseView) admitEntry(sel scanSelection, e sourcecatalog.Entry) sourcecatalog.WalkStep {
	if e.IsSymlink || !v.admits(sel, e.Path, e.IsDir) || !e.IsDir && !fs.FileMode(e.Mode).IsRegular() {
		return sourcecatalog.WalkSkip
	}
	return sourcecatalog.WalkContinue
}

// takes reports whether the selection includes an admitted file: one it names,
// one that the graph reads by its name, or one whose first line states a
// supported language. Recognizing a
// language from the rest of the text is left to files asked for by name.
func (v *DatabaseView) takes(ctx context.Context, sel scanSelection, name string) (bool, error) {
	if sel.names(name) || v.reads(name) {
		return true, v.admitText(name)
	}
	taken, err := filekind.StatesLanguage(ctx, name, func() ([]byte, error) { return v.head(ctx, name) })
	if !taken || err != nil {
		return false, err
	}
	return true, v.admitText(name)
}

// admitText refuses a file whose text a path rule keeps closed, saved, unsaved
// or stored, and puts it on the call's result.
func (v *DatabaseView) admitText(name string) error {
	err := projectpaths.AdmitRuledRead(v.Tools, filepath.Join(v.Root.Path, filepath.FromSlash(name)))
	var ruled *projectpaths.PathRuleError
	if errors.As(err, &ruled) {
		projectpaths.RecordLeftOut(v.Tools.Effects.Out, ruled)
	}
	return err
}

func (v *DatabaseView) head(ctx context.Context, name string) ([]byte, error) {
	if err := v.admitText(name); err != nil {
		return nil, err
	}
	if draft := v.draftsAtPin[name]; draft.ID != "" {
		h := v.heldText()
		h.mu.Lock()
		defer h.mu.Unlock()
		item, err := v.captureLocked(ctx, name)
		if err != nil {
			return nil, err
		}
		defer item.drop()
		if item.oversized {
			return slices.Clone(item.header[:min(len(item.header), filekind.HeadBytes)]), nil
		}
		return []byte(item.text[:min(len(item.text), filekind.HeadBytes)]), nil
	}
	if v.Head == nil {
		return nil, graph.ErrRevoked
	}
	head, err := v.Head(ctx, filepath.Join(v.Root.Path, filepath.FromSlash(name)), filekind.HeadBytes)
	if err != nil {
		// A file that cannot be opened states nothing.
		return nil, ctx.Err()
	}
	return head, nil
}

// selectDrafts returns the unsaved documents that the selection may include.
func (v *DatabaseView) selectDrafts(sel scanSelection) map[string]tools.EditorDocumentState {
	out := map[string]tools.EditorDocumentState{}
	for name, state := range v.draftsAtPin {
		if sel.acceptsFile(name) && v.admitsPath(sel, name) {
			out[name] = state
		}
	}
	return out
}

// answeredByIndex reports whether a complete listing holds every file that a
// resolved prefix can match, given the listed files that match it.
func (v *DatabaseView) answeredByIndex(sel scanSelection, matched []graph.File) bool {
	if sel.unlisted || sel.refused || len(matched) == 0 {
		return false
	}
	if strings.HasSuffix(sel.prefix, "/") || slices.ContainsFunc(matched, func(f graph.File) bool { return f.Path == sel.prefix }) {
		return true
	}
	// The prefix may also name a file that states no language.
	if strings.Contains(sel.prefix, "_") {
		return false
	}
	info, err := os.Lstat(filepath.Join(v.Root.Path, filepath.FromSlash(sel.prefix)))
	return errors.Is(err, fs.ErrNotExist) || err == nil && info.IsDir()
}
