//go:build linux

package launchguard

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"golang.org/x/sys/unix"
)

// NixOS names the physical generation and every admitted code root explicitly.
// Only the store directory itself has different ownership-mode semantics.
func (policy GenerationPolicy) validateNixSelection() error {
	if policy.NixStore == "" {
		return nil
	}
	if policy.NixStore != "/nix/store" || policy.LogicalInstallRoot != policy.GenerationRoot {
		return errors.New("invalid Nix generation selection")
	}
	paths := append([]string{policy.GenerationRoot}, policy.LibraryRoots...)
	paths = append(paths, policy.SystemExecutables...)
	for _, path := range paths {
		rel, inside := strings.CutPrefix(path, policy.NixStore+"/")
		name, suffix, _ := strings.Cut(rel, "/")
		hash, derivation, ok := strings.Cut(name, "-")
		if !inside || filepath.Clean(path) != path || !ok || derivation == "" || len(hash) != 32 || suffix == "" ||
			strings.Trim(hash, "0123456789abcdfghijklmnpqrsvwxyz") != "" {
			return errors.New("Nix launch root must select a path inside a named store output")
		}
	}
	return nil
}

func (policy GenerationPolicy) openSelected(path string, directory bool) (*os.File, error) {
	if policy.NixStore == "" || path == "/" {
		return openRootControlled(path, directory)
	}
	if err := policy.validateNixSelection(); err != nil {
		return nil, err
	}
	if filepath.Clean(path) != path {
		return nil, errors.New("unclean Nix launch path")
	}
	selected := path == policy.GenerationRoot || strings.HasPrefix(path, policy.GenerationRoot+"/")
	for _, root := range policy.LibraryRoots {
		selected = selected || path == root || strings.HasPrefix(path, root+"/")
	}
	for _, executable := range policy.SystemExecutables {
		selected = selected || path == executable
	}
	if !selected {
		return nil, errors.New("Nix launch path is outside selected code roots")
	}
	parent, err := openRootControlled(filepath.Dir(policy.NixStore), true)
	if err != nil {
		return nil, err
	}
	defer parent.Close()
	store, err := openCheckedAt(parent, filepath.Base(policy.NixStore), true, trustedNixStore)
	if err != nil {
		return nil, err
	}
	defer store.Close()
	var fs unix.Statfs_t
	if err := unix.Fstatfs(int(store.Fd()), &fs); err != nil {
		return nil, err
	}
	if fs.Flags&unix.ST_RDONLY == 0 {
		return nil, errors.New("protected launch requires a read-only Nix store mount")
	}
	return openCheckedAt(store, strings.TrimPrefix(path, policy.NixStore+"/"), directory, immutableNixObject)
}

func trustedNixStore(info os.FileInfo) error {
	facts, ok := info.Sys().(*syscall.Stat_t)
	mode := info.Mode()
	if !ok || facts.Uid != trustedOwner || !info.IsDir() || mode.Perm()&0o002 != 0 || (mode.Perm()&0o020 != 0 && mode&os.ModeSticky == 0) {
		return errors.New("Nix store must be root-owned and sticky when group-writable")
	}
	return nil
}

func immutableNixObject(info os.FileInfo) error {
	if err := trustedObject(info); err != nil {
		return err
	}
	if info.Mode().Perm()&0o222 != 0 {
		return errors.New("Nix launch path contains a mutable object")
	}
	return nil
}
