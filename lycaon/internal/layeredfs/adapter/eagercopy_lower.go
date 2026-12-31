package adapter

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path"
	"path/filepath"
	"slices"
	"sort"
	"strings"

	"github.com/lycaon/lycaon/internal/layeredfs"
)

func collectGrantIDs(grants []RootGrant) []string {
	ids := make([]string, 0, len(grants))
	for _, g := range grants {
		ids = append(ids, g.RootID)
	}
	return ids
}

func suggestSubroots(grants []RootGrant) []string {
	var suggestions []string
	for _, g := range grants {
		entries, err := os.ReadDir(g.SourcePath)
		if err != nil {
			continue
		}
		for _, e := range entries {
			if e.IsDir() && e.Name() != ".git" && !strings.HasPrefix(e.Name(), ".") {
				suggestions = append(suggestions, g.RootID+":"+e.Name())
			}
		}
	}
	sort.Strings(suggestions)
	return suggestions
}

// pristineLowerProvider serves a root's exact base to Core: names and modes from the stat manifest
// and bytes from the pristine tree, so a worker's edits in the working tree never reach a trunk lookup.
type pristineLowerProvider struct {
	pristineDir string
	records     map[string]statRecord
	children    map[string][]string
}

func newPristineLowerProvider(rootID, pristineDir string, all []statRecord) *pristineLowerProvider {
	records := make(map[string]statRecord)
	childSet := make(map[string]map[string]struct{})
	addChild := func(parent, name string) {
		if name == "" || name == "." {
			return
		}
		m := childSet[parent]
		if m == nil {
			m = make(map[string]struct{})
			childSet[parent] = m
		}
		m[name] = struct{}{}
	}
	for _, rec := range all {
		if rec.Root != rootID {
			continue
		}
		rel := cleanLowerRel(rec.Rel)
		if rel == "" {
			continue
		}
		records[rel] = rec
		cur := rel
		for {
			parent := path.Dir(cur)
			base := path.Base(cur)
			if parent == "." || parent == "" {
				addChild("", base)
				break
			}
			addChild(parent, base)
			cur = parent
		}
	}
	children := make(map[string][]string, len(childSet))
	for parent, m := range childSet {
		names := make([]string, 0, len(m))
		for name := range m {
			names = append(names, name)
		}
		sort.Strings(names)
		children[parent] = names
	}
	return &pristineLowerProvider{pristineDir: pristineDir, records: records, children: children}
}

func cleanLowerRel(rel string) string {
	clean := strings.TrimPrefix(path.Clean(filepath.ToSlash(rel)), "/")
	if clean == "." {
		return ""
	}
	return clean
}

func (p *pristineLowerProvider) Lstat(rel string) (layeredfs.LowerEntry, error) {
	clean := cleanLowerRel(rel)
	if clean == "" {
		return layeredfs.LowerEntry{Kind: layeredfs.EntryDirectory, Mode: fs.ModeDir | 0o755, Nlink: 2}, nil
	}
	rec, ok := p.records[clean]
	if !ok {
		return layeredfs.LowerEntry{}, os.ErrNotExist
	}
	return layeredfs.LowerEntry{
		Kind: rec.Kind, Mode: rec.fileMode(), Size: rec.Size, ModTime: rec.modTime(), Nlink: 1, LinkTarget: rec.LinkTarget,
	}, nil
}

func (p *pristineLowerProvider) Readlink(rel string) (string, error) {
	rec, ok := p.records[cleanLowerRel(rel)]
	if !ok {
		return "", os.ErrNotExist
	}
	if rec.Kind != layeredfs.EntrySymlink {
		return "", os.ErrInvalid
	}
	return rec.LinkTarget, nil
}

func (p *pristineLowerProvider) ReadDir(rel string) ([]layeredfs.LowerDirEntry, error) {
	clean := cleanLowerRel(rel)
	if clean != "" {
		rec, ok := p.records[clean]
		if !ok {
			return nil, os.ErrNotExist
		}
		if rec.Kind != layeredfs.EntryDirectory {
			return nil, os.ErrInvalid
		}
	}
	names := p.children[clean]
	out := make([]layeredfs.LowerDirEntry, 0, len(names))
	for _, name := range names {
		childRel := name
		if clean != "" {
			childRel = clean + "/" + name
		}
		rec := p.records[childRel]
		out = append(out, layeredfs.LowerDirEntry{Name: name, Kind: rec.Kind, Mode: rec.fileMode()})
	}
	return out, nil
}

func (p *pristineLowerProvider) OpenRead(rel string) (layeredfs.ReadSeekCloser, layeredfs.LowerEntry, error) {
	entry, err := p.Lstat(rel)
	if err != nil {
		return nil, layeredfs.LowerEntry{}, err
	}
	if entry.Kind != layeredfs.EntryRegular {
		return nil, layeredfs.LowerEntry{}, os.ErrInvalid
	}
	f, err := contentOpen(filepath.Join(p.pristineDir, filepath.FromSlash(cleanLowerRel(rel))))
	if err != nil {
		return nil, layeredfs.LowerEntry{}, err
	}
	return f, entry, nil
}

func (p *pristineLowerProvider) ListXattr(rel string) (map[string][]byte, error) {
	clean := cleanLowerRel(rel)
	if clean == "" {
		return nil, nil
	}
	if _, ok := p.records[clean]; !ok {
		return nil, os.ErrNotExist
	}
	return readPathXattrs(filepath.Join(p.pristineDir, filepath.FromSlash(clean)))
}

func parentEntriesForRoot(pl layeredfs.ParentLayer, rootID string) (map[string]layeredfs.ParentEntry, error) {
	if snap, ok := pl.(interface {
		EntriesForRoot(string) map[string]layeredfs.ParentEntry
	}); ok {
		return snap.EntriesForRoot(rootID), nil
	}
	out := make(map[string]layeredfs.ParentEntry)
	var walk func(dir string) error
	walk = func(dir string) error {
		children, err := pl.ListDir(layeredfs.QualifiedPath{RootID: rootID, Rel: dir})
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				return nil
			}
			return err
		}
		for name, pe := range children {
			rel := name
			if dir != "." && dir != "" {
				rel = dir + "/" + name
			}
			out[rel] = pe
			if pe.Kind == layeredfs.EntryDirectory {
				if err := walk(rel); err != nil {
					return err
				}
			}
		}
		return nil
	}
	if err := walk("."); err != nil {
		return nil, err
	}
	return out, nil
}

// overlayParentLayersOnRoots writes a parent chain, given newest first, into the copied trees.
func overlayParentLayersOnRoots(roots []PreparedRoot, parents []layeredfs.ParentLayer) error {
	if len(parents) == 0 {
		return nil
	}
	for _, r := range roots {
		w := NewTreeWriter(r.WorkspacePath)
		for _, pl := range slices.Backward(parents) {
			if err := overlayParentLayer(w, r.RootID, pl); err != nil {
				return err
			}
		}
		if err := w.Finish(); err != nil {
			return err
		}
	}
	return nil
}

func overlayParentLayer(w *TreeWriter, rootID string, pl layeredfs.ParentLayer) error {
	entries, err := parentEntriesForRoot(pl, rootID)
	if err != nil {
		return err
	}
	maps.DeleteFunc(entries, func(_ string, pe layeredfs.ParentEntry) bool { return pe.Synthetic })
	w.Begin(func(rel string) bool { _, ok := entries[rel]; return ok })
	rels := slices.SortedFunc(maps.Keys(entries), func(a, b string) int {
		return CompareRebuildOrder(a, entries[a].Kind == layeredfs.EntryAbsent, b, entries[b].Kind == layeredfs.EntryAbsent)
	})
	for _, rel := range rels {
		err := w.Apply(rel, entries[rel], func() ([]byte, error) {
			rc, err := pl.OpenContent(layeredfs.QualifiedPath{RootID: rootID, Rel: rel})
			if err != nil {
				return nil, err
			}
			defer func() { _ = rc.Close() }()
			return io.ReadAll(rc)
		})
		if err != nil {
			return fmt.Errorf("apply parent entry %s: %w", rel, err)
		}
	}
	return nil
}

// parentEntry is what the parent checkpoints have at qp. Below a folder they removed or replaced
// that is nothing, whatever the project has gained there since.
func (s *statCapture) parentEntry(qp layeredfs.QualifiedPath) (layeredfs.ParentEntry, bool, error) {
	if hidden, err := s.hiddenByParents(path.Dir(qp.Rel), qp.RootID); err != nil || hidden {
		return layeredfs.ParentEntry{Kind: layeredfs.EntryAbsent}, hidden, err
	}
	var synthetic layeredfs.ParentEntry
	var hasSynthetic bool
	for _, parent := range s.parents {
		pe, ok, err := parent.Lookup(qp)
		if err != nil {
			return layeredfs.ParentEntry{}, false, err
		}
		if !ok {
			continue
		}
		if pe.Synthetic {
			if !hasSynthetic {
				synthetic, hasSynthetic = pe, true
			}
			continue
		}
		return pe, true, nil
	}
	if hasSynthetic {
		if _, inManifest := s.manifest[qp]; !inManifest {
			return synthetic, true, nil
		}
	}
	return layeredfs.ParentEntry{}, false, nil
}

func (s *statCapture) hiddenByParents(dir, rootID string) (bool, error) {
	if dir == "." || len(s.parents) == 0 {
		return false, nil
	}
	qp := layeredfs.QualifiedPath{RootID: rootID, Rel: dir}
	if hidden, ok := s.hiddenDirs[qp]; ok {
		return hidden, nil
	}
	pe, ok, err := s.parentEntry(qp)
	if err != nil {
		return false, err
	}
	if s.hiddenDirs == nil {
		s.hiddenDirs = make(map[layeredfs.QualifiedPath]bool)
	}
	s.hiddenDirs[qp] = ok && pe.Kind != layeredfs.EntryDirectory
	return s.hiddenDirs[qp], nil
}

func (s *statCapture) effectiveBaseKind(qp layeredfs.QualifiedPath) (layeredfs.EntryKind, error) {
	pe, ok, err := s.parentEntry(qp)
	if err != nil || ok {
		return pe.Kind, err
	}
	if rec, ok := s.manifest[qp]; ok {
		return rec.Kind, nil
	}
	return layeredfs.EntryAbsent, nil
}
