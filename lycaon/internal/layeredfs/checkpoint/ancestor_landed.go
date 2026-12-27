package checkpoint

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/layeredfs"
)

// AncestorStillLanded checks whether a recorded ancestor checkpoint still stands on target.
func (pr *Promoter) AncestorStillLanded(anc Manifest) (bool, map[string]TargetObservation, error) {
	stillLanded, _, observations, err := pr.AncestorLandingState(anc, nil)
	return stillLanded, observations, err
}

// AncestorLandingState checks whether a recorded ancestor checkpoint still stands on target,
// returning which non-dropped entries have been taken back to their base. Entries in dropped were
// left out by choice during landing and are never counted as undone. Every observed entry and
// parent directory listing is returned for preview revalidation.
func (pr *Promoter) AncestorLandingState(anc Manifest, dropped map[layeredfs.QualifiedPath]bool) (bool, map[layeredfs.QualifiedPath]bool, map[string]TargetObservation, error) {
	pr.targets.holdRoots()
	defer pr.targets.releaseRoots()
	observations := make(map[string]TargetObservation)
	var undone map[layeredfs.QualifiedPath]bool
	stillLanded := true
	for _, e := range anc.Entries {
		if dropped[e.Path] {
			continue
		}
		if strings.TrimSpace(pr.targets.roots[e.Path.RootID]) == "" {
			// A folder no longer attached to the project cannot answer and must not block landing.
			continue
		}
		cur, err := pr.targets.observeExactChain(e.Path, observations)
		if err != nil {
			return false, nil, nil, err
		}
		diff := diffParentEntry(e)
		if diff.empty() {
			continue
		}
		if targetMatchesChangedBase(cur, e.Base, diff) {
			stillLanded = false
			if undone == nil {
				undone = make(map[layeredfs.QualifiedPath]bool)
			}
			undone[e.Path] = true
		}
	}
	return stillLanded, undone, observations, nil
}

func exactObsKey(qp layeredfs.QualifiedPath) string {
	return "exact:" + pathKey(qp)
}

func (tree *promotionTargets) observeExactChain(qpath layeredfs.QualifiedPath, out map[string]TargetObservation) (TargetObservation, error) {
	root, err := tree.openTargetRoot(qpath.RootID)
	if err != nil {
		return TargetObservation{}, fmt.Errorf("observe %s: %w", qpath.Rel, err)
	}
	defer func() { _ = root.Close() }()

	rel := filepath.ToSlash(filepath.Clean(qpath.Rel))
	if rel == "." || rel == "" {
		obs, _, err := observeHeldDir(root.root, layeredfs.QualifiedPath{RootID: qpath.RootID, Rel: "."})
		if err != nil {
			return TargetObservation{}, fmt.Errorf("observe %s: %w", qpath.Rel, err)
		}
		if out != nil {
			out[exactObsKey(obs.Path)] = obs
		}
		return obs, nil
	}
	parts := strings.Split(rel, "/")
	dir := root.root
	var opened []*os.Root
	defer func() {
		for i := len(opened) - 1; i >= 0; i-- {
			_ = opened[i].Close()
		}
	}()

	curRel := "."
	for i, part := range parts {
		dirPath := layeredfs.QualifiedPath{RootID: qpath.RootID, Rel: curRel}
		dirObs, names, err := observeHeldDir(dir, dirPath)
		if err != nil {
			return TargetObservation{}, fmt.Errorf("observe %s: %w", qpath.Rel, err)
		}
		if out != nil {
			out[exactObsKey(dirPath)] = dirObs
		}
		if !slices.Contains(names, part) {
			absent := TargetObservation{Path: qpath, target: qpath, Kind: layeredfs.EntryAbsent, ExactName: true}
			if out != nil {
				out[exactObsKey(qpath)] = absent
			}
			return absent, nil
		}
		info, err := dir.Lstat(part)
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				absent := TargetObservation{Path: qpath, target: qpath, Kind: layeredfs.EntryAbsent, ExactName: true}
				if out != nil {
					out[exactObsKey(qpath)] = absent
				}
				return absent, nil
			}
			return TargetObservation{}, fmt.Errorf("observe %s: %w", qpath.Rel, err)
		}
		stepRel := part
		if curRel != "." {
			stepRel = curRel + "/" + part
		}
		stepPath := layeredfs.QualifiedPath{RootID: qpath.RootID, Rel: stepRel}
		if i < len(parts)-1 {
			if !info.IsDir() {
				// Intermediate component is a symlink or file: never follow; record blocker and report entry absent.
				blocker, err := observeHeldLeaf(dir, part, info, stepPath)
				if err != nil {
					return TargetObservation{}, fmt.Errorf("observe %s: %w", qpath.Rel, err)
				}
				if out != nil {
					out[exactObsKey(stepPath)] = blocker
					absent := TargetObservation{Path: qpath, target: qpath, Kind: layeredfs.EntryAbsent, ExactName: true}
					out[exactObsKey(qpath)] = absent
					return absent, nil
				}
				return TargetObservation{Path: qpath, target: qpath, Kind: layeredfs.EntryAbsent, ExactName: true}, nil
			}
			child, err := fspath.OpenDirectory(dir, part, info)
			if err != nil {
				return TargetObservation{}, fmt.Errorf("observe %s: %w", qpath.Rel, err)
			}
			opened = append(opened, child)
			dir = child
			curRel = stepRel
			continue
		}
		leaf, err := observeHeldLeaf(dir, part, info, qpath)
		if err != nil {
			return TargetObservation{}, fmt.Errorf("observe %s: %w", qpath.Rel, err)
		}
		if out != nil {
			out[exactObsKey(qpath)] = leaf
		}
		return leaf, nil
	}
	return TargetObservation{Path: qpath, target: qpath, Kind: layeredfs.EntryAbsent, ExactName: true}, nil
}

func (tree *promotionTargets) observeExactTarget(qpath layeredfs.QualifiedPath) (TargetObservation, error) {
	return tree.observeExactChain(qpath, nil)
}

func observeHeldDir(dir *os.Root, qpath layeredfs.QualifiedPath) (TargetObservation, []string, error) {
	f, err := dir.Open(".")
	if err != nil {
		return TargetObservation{}, nil, err
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil {
		return TargetObservation{}, nil, err
	}
	attrs, err := layeredfs.FileXattrs(f)
	if err != nil {
		return TargetObservation{}, nil, err
	}
	entries, err := f.ReadDir(-1)
	if err != nil {
		return TargetObservation{}, nil, err
	}
	names := make([]string, 0, len(entries))
	listing := make([]string, 0, len(entries))
	for _, entry := range entries {
		names = append(names, entry.Name())
		listing = append(listing, entry.Name()+"\x00"+entry.Type().String())
	}
	slices.Sort(listing)
	raw, err := json.Marshal(listing)
	if err != nil {
		return TargetObservation{}, nil, err
	}
	obs := TargetObservation{
		Path:            qpath,
		target:          qpath,
		Kind:            layeredfs.EntryDirectory,
		Mode:            info.Mode(),
		Size:            info.Size(),
		ModTime:         info.ModTime(),
		Xattrs:          attrs,
		DirectorySHA256: sha256Hex(raw),
		DirEmpty:        len(entries) == 0,
		ExactName:       true,
	}
	return obs, names, nil
}

func observeHeldLeaf(dir *os.Root, name string, info fs.FileInfo, qpath layeredfs.QualifiedPath) (TargetObservation, error) {
	obs := TargetObservation{
		Path:      qpath,
		target:    qpath,
		Mode:      info.Mode(),
		Size:      info.Size(),
		ModTime:   info.ModTime(),
		ExactName: true,
	}
	if info.Mode()&fs.ModeSymlink != 0 {
		obs.Kind = layeredfs.EntrySymlink
		var err error
		obs.LinkTarget, err = dir.Readlink(name)
		return obs, err
	}
	if !info.Mode().IsRegular() && !info.IsDir() {
		return TargetObservation{}, fmt.Errorf("checkpoint: unsupported target entry type %s", info.Mode())
	}
	file, err := dir.Open(name)
	if err != nil {
		return TargetObservation{}, err
	}
	defer func() { _ = file.Close() }()
	held, err := file.Stat()
	if err != nil {
		return TargetObservation{}, err
	}
	if !os.SameFile(info, held) {
		return TargetObservation{}, ErrStalePreviewTargetChanged
	}
	obs.Mode, obs.Size, obs.ModTime = held.Mode(), held.Size(), held.ModTime()
	obs.Xattrs, err = layeredfs.FileXattrs(file)
	if err != nil {
		return TargetObservation{}, err
	}
	if held.IsDir() {
		obs.Kind = layeredfs.EntryDirectory
		entries, err := file.ReadDir(-1)
		if err != nil {
			return TargetObservation{}, err
		}
		listing := make([]string, 0, len(entries))
		for _, entry := range entries {
			listing = append(listing, entry.Name()+"\x00"+entry.Type().String())
		}
		slices.Sort(listing)
		raw, err := json.Marshal(listing)
		if err != nil {
			return TargetObservation{}, err
		}
		obs.DirectorySHA256 = sha256Hex(raw)
		obs.DirEmpty = len(entries) == 0
		return obs, nil
	}
	obs.Kind = layeredfs.EntryRegular
	body, err := io.ReadAll(file)
	if err != nil {
		return TargetObservation{}, err
	}
	obs.SHA256 = sha256Hex(body)
	return obs, nil
}

type parentEntryDiff struct {
	kindChanged    bool
	contentChanged bool
	linkChanged    bool
	permChanged    bool
	changedAttrs   []string
}

func (d parentEntryDiff) empty() bool {
	return !d.kindChanged && !d.contentChanged && !d.linkChanged && !d.permChanged && len(d.changedAttrs) == 0
}

func diffParentEntry(e ManifestEntry) parentEntryDiff {
	finalKind := e.Kind
	if e.Deleted {
		finalKind = layeredfs.EntryAbsent
	}
	diff := parentEntryDiff{kindChanged: e.Base.Kind != finalKind}
	switch e.Base.Kind {
	case layeredfs.EntryRegular:
		if finalKind != layeredfs.EntryRegular {
			diff.contentChanged = true
			diff.permChanged = e.Base.Mode != 0
		} else {
			diff.contentChanged = e.Base.SHA256 != e.Final.SHA256 || e.Base.Size != e.Final.Size
			diff.permChanged = e.Base.Mode != 0 && e.Final.Mode != 0 && e.Base.Mode.Perm() != e.Final.Mode.Perm()
		}
	case layeredfs.EntrySymlink:
		diff.linkChanged = finalKind != layeredfs.EntrySymlink || e.Base.LinkTarget != e.Final.LinkTarget
	case layeredfs.EntryDirectory:
		if finalKind != layeredfs.EntryDirectory {
			diff.permChanged = e.Base.Mode != 0
		} else {
			diff.permChanged = e.Base.Mode != 0 && e.Final.Mode != 0 && e.Base.Mode.Perm() != e.Final.Mode.Perm()
		}
	case layeredfs.EntryAbsent, layeredfs.EntryFIFO, layeredfs.EntrySocket:
	}
	for name := range e.Base.Xattrs {
		if !sameAttribute(e.Base.Xattrs, e.Final.Xattrs, name) {
			diff.changedAttrs = append(diff.changedAttrs, name)
		}
	}
	for name := range e.Final.Xattrs {
		if _, inBase := e.Base.Xattrs[name]; !inBase {
			diff.changedAttrs = append(diff.changedAttrs, name)
		}
	}
	return diff
}

// targetMatchesChangedBase compares only the fields that the parent changed between base and final.
func targetMatchesChangedBase(cur TargetObservation, base layeredfs.BaseCapture, diff parentEntryDiff) bool {
	if cur.Kind != base.Kind {
		return false
	}
	if diff.contentChanged && (cur.SHA256 != base.SHA256 || cur.Size != base.Size) {
		return false
	}
	if diff.linkChanged && cur.LinkTarget != base.LinkTarget {
		return false
	}
	if diff.permChanged && cur.Mode.Perm() != base.Mode.Perm() {
		return false
	}
	for _, name := range diff.changedAttrs {
		if !sameAttribute(cur.Xattrs, base.Xattrs, name) {
			return false
		}
	}
	return true
}
