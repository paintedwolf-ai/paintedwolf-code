package checkpoint

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"slices"

	"github.com/lycaon/lycaon/internal/layeredfs"
)

// openTargetRoot opens a target root and checks it is the directory its path names. A transaction
// holding its roots opens and checks each once.
func (tree *promotionTargets) openTargetRoot(id string) (*targetRoot, error) {
	tree.mu.Lock()
	defer tree.mu.Unlock()
	if held := tree.held[id]; held != nil {
		return held, nil
	}
	name, ok := tree.roots[id]
	if !ok {
		return nil, layeredfs.ErrInvalidRoot
	}
	tree.observe.saw("open_root")
	before, err := os.Lstat(name)
	if err != nil {
		return nil, err
	}
	if !before.IsDir() {
		return nil, layeredfs.ErrInvalidRoot
	}
	root, err := os.OpenRoot(name)
	if err != nil {
		return nil, err
	}
	held, err := root.Stat(".")
	if err != nil || !os.SameFile(before, held) {
		_ = root.Close()
		if err != nil {
			return nil, err
		}
		return nil, ErrStalePreviewTargetChanged
	}
	opened := &targetRoot{root: root, observe: tree.observe}
	if tree.held != nil {
		opened.held = true
		tree.held[id] = opened
	}
	return opened, nil
}

func (tree *promotionTargets) nameFolding(dir string) (folding layeredfs.NameFolding, known bool) {
	if tree.folding != nil {
		return tree.folding(dir)
	}
	return layeredfs.KnownNameFolding(dir)
}

// holdRoots keeps each target root open from its first use until the matching releaseRoots. Holds
// nest, so overlapping passes share the roots and the last release closes them.
func (tree *promotionTargets) holdRoots() {
	tree.mu.Lock()
	defer tree.mu.Unlock()
	if tree.holds == 0 {
		tree.held = map[string]*targetRoot{}
	}
	tree.holds++
}

func (tree *promotionTargets) releaseRoots() {
	tree.mu.Lock()
	defer tree.mu.Unlock()
	if tree.holds == 0 {
		return
	}
	if tree.holds--; tree.holds > 0 {
		return
	}
	for _, root := range tree.held {
		_ = root.root.Close()
	}
	tree.held = nil
}

func (tree *promotionTargets) observeTarget(qpath layeredfs.QualifiedPath) (TargetObservation, error) {
	root, err := tree.openTargetRoot(qpath.RootID)
	if err != nil {
		return TargetObservation{}, err
	}
	defer func() { _ = root.Close() }()
	info, err := root.Lstat(qpath.Rel)
	if err != nil {
		if isAbsent(err) {
			return TargetObservation{Path: qpath, target: qpath, Kind: layeredfs.EntryAbsent}, nil
		}
		if errors.Is(err, fs.ErrPermission) {
			return hiddenTarget(qpath), nil
		}
		return TargetObservation{}, err
	}
	return observeEntry(root, qpath.Rel, info, qpath)
}

// hiddenTarget is the answer for a path in a folder that this user cannot enter.
func hiddenTarget(qpath layeredfs.QualifiedPath) TargetObservation {
	return TargetObservation{Path: qpath, target: qpath, Unreadable: true}
}

type entryReader interface {
	Open(name string) (*os.File, error)
	Readlink(name string) (string, error)
}

// observeEntry reads the entry that info describes. One whose permissions shut this user out is
// observed without its content.
func observeEntry(root entryReader, name string, info fs.FileInfo, qpath layeredfs.QualifiedPath) (TargetObservation, error) {
	obs := TargetObservation{Path: qpath, target: qpath, Mode: info.Mode(), Size: info.Size(), ModTime: info.ModTime()}
	var err error
	if info.Mode()&fs.ModeSymlink != 0 {
		obs.Kind = layeredfs.EntrySymlink
		obs.LinkTarget, err = root.Readlink(name)
		return obs, err
	}
	if !info.Mode().IsRegular() && !info.IsDir() {
		return TargetObservation{}, fmt.Errorf("checkpoint: unsupported target entry type %s", info.Mode())
	}
	obs.Kind = layeredfs.EntryRegular
	if info.IsDir() {
		obs.Kind = layeredfs.EntryDirectory
	}
	file, err := root.Open(name)
	if errors.Is(err, fs.ErrPermission) {
		obs.Unreadable = true
		return obs, nil
	}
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
		entries, readErr := file.ReadDir(-1)
		if readErr != nil {
			return TargetObservation{}, readErr
		}
		names := make([]string, 0, len(entries))
		for _, entry := range entries {
			names = append(names, entry.Name()+"\x00"+entry.Type().String())
		}
		slices.Sort(names)
		raw, err := json.Marshal(names)
		if err != nil {
			return TargetObservation{}, err
		}
		obs.DirectorySHA256 = sha256Hex(raw)
		obs.DirEmpty = len(entries) == 0
		return obs, nil
	}
	obs.SHA256, _, err = hashCopy(io.Discard, file)
	if err != nil {
		return TargetObservation{}, err
	}
	return obs, nil
}

// observedContent is what an observed file holds. A large body stays in the project until it lands.
func (tree *promotionTargets) observedContent(observed TargetObservation) (Content, error) {
	if observed.Size <= MaxMergeBytes {
		body, err := tree.readObservedTarget(observed)
		return HeldContent(body), err
	}
	return Content{SHA256: observed.SHA256, Large: true, Source: func(to io.Writer) error {
		root, err := tree.openTargetRoot(observed.target.RootID)
		if err != nil {
			return err
		}
		defer func() { _ = root.Close() }()
		file, err := root.root.Open(observed.target.Rel)
		if err != nil {
			return err
		}
		defer func() { _ = file.Close() }()
		_, err = io.Copy(to, file)
		return err
	}}, nil
}

func (tree *promotionTargets) readObservedTarget(observed TargetObservation) ([]byte, error) {
	root, err := tree.openTargetRoot(observed.target.RootID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = root.Close() }()
	body, err := root.ReadFile(observed.target.Rel)
	if err != nil {
		return nil, err
	}
	if int64(len(body)) != observed.Size || sha256Hex(body) != observed.SHA256 {
		return nil, ErrStalePreviewTargetChanged
	}
	return body, nil
}
