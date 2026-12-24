package checkpoint

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"slices"
	"syscall"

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
	tree.ops.add("open_root")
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
	opened := &targetRoot{root: root, ops: tree.ops}
	if tree.held != nil {
		opened.held = true
		tree.held[id] = opened
	}
	return opened, nil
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
		if errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) {
			return TargetObservation{Path: qpath, Kind: layeredfs.EntryAbsent}, nil
		}
		return TargetObservation{}, err
	}
	obs := TargetObservation{Path: qpath, Mode: info.Mode(), Size: info.Size(), ModTime: info.ModTime()}
	if info.Mode()&fs.ModeSymlink != 0 {
		obs.Kind = layeredfs.EntrySymlink
		obs.LinkTarget, err = root.Readlink(qpath.Rel)
		return obs, err
	}
	if !info.Mode().IsRegular() && !info.IsDir() {
		return TargetObservation{}, fmt.Errorf("checkpoint: unsupported target entry type %s", info.Mode())
	}
	file, err := root.Open(qpath.Rel)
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
	if held.IsDir() {
		obs.Kind = layeredfs.EntryDirectory
		entries, err := readEntries(file)
		if err != nil {
			return TargetObservation{}, err
		}
		obs.DirEmpty = len(entries) == 0
		obs.DirectorySHA256, err = directoryDigest(entries)
		return obs, err
	}
	obs.Kind = layeredfs.EntryRegular
	body, err := io.ReadAll(file)
	if err != nil {
		return TargetObservation{}, err
	}
	obs.SHA256 = sha256Hex(body)
	return obs, nil
}

// directoryEntries lists a directory by name with the type of each entry.
func (tree *promotionTargets) directoryEntries(qpath layeredfs.QualifiedPath) (map[string]fs.FileMode, error) {
	root, err := tree.openTargetRoot(qpath.RootID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = root.Close() }()
	directory, err := root.Open(qpath.Rel)
	if err != nil {
		return nil, err
	}
	defer func() { _ = directory.Close() }()
	return readEntries(directory)
}

func readEntries(directory *os.File) (map[string]fs.FileMode, error) {
	entries, err := directory.ReadDir(-1)
	if err != nil {
		return nil, err
	}
	out := make(map[string]fs.FileMode, len(entries))
	for _, entry := range entries {
		out[entry.Name()] = entry.Type()
	}
	return out, nil
}

func (tree *promotionTargets) childNames(qpath layeredfs.QualifiedPath) ([]string, error) {
	entries, err := tree.directoryEntries(qpath)
	return slices.Sorted(maps.Keys(entries)), err
}

// directoryDigest identifies a directory's listing by the names and types in it.
func directoryDigest(entries map[string]fs.FileMode) (string, error) {
	names := make([]string, 0, len(entries))
	for name, kind := range entries {
		names = append(names, name+"\x00"+kind.String())
	}
	slices.Sort(names)
	raw, err := json.Marshal(names)
	if err != nil {
		return "", err
	}
	return sha256Hex(raw), nil
}

func (tree *promotionTargets) readObservedTarget(observed TargetObservation) ([]byte, error) {
	root, err := tree.openTargetRoot(observed.Path.RootID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = root.Close() }()
	body, err := root.ReadFile(observed.Path.Rel)
	if err != nil {
		return nil, err
	}
	if int64(len(body)) != observed.Size || sha256Hex(body) != observed.SHA256 {
		return nil, ErrStalePreviewTargetChanged
	}
	return body, nil
}
