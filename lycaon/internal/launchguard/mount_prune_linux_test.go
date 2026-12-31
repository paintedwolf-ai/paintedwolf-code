//go:build linux

package launchguard

import (
	"errors"
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/sys/unix"
)

// Runs inside the preparation fixture's private initial-root mount namespace.
func checkAdministrativePruning() error {
	root, err := os.MkdirTemp("/run", "pw-mount-prune-")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(root) }()
	for _, name := range []string{"lower", "upper", "work", "overlay"} {
		if err := os.Mkdir(filepath.Join(root, name), 0755); err != nil {
			return err
		}
	}
	if err := os.WriteFile(filepath.Join(root, "lower", "payload"), []byte("administrative overlay"), 0644); err != nil {
		return err
	}
	overlay := filepath.Join(root, "overlay")
	options := "lowerdir=" + filepath.Join(root, "lower") + ",upperdir=" + filepath.Join(root, "upper") + ",workdir=" + filepath.Join(root, "work")
	if err := unix.Mount("overlay", overlay, "overlay", 0, options); err != nil {
		return err
	}
	defer func() { _ = unix.Unmount(overlay, unix.MNT_DETACH) }()
	namespace := filepath.Join(root, "namespace")
	if err := os.WriteFile(namespace, nil, 0600); err != nil {
		return err
	}
	if err := unix.Mount("/proc/self/ns/net", namespace, "", unix.MS_BIND, ""); err != nil {
		return err
	}
	defer func() { _ = unix.Unmount(namespace, unix.MNT_DETACH) }()
	other := filepath.Join(root, "ramfs")
	if err := os.Mkdir(other, 0755); err != nil {
		return err
	}
	if err := unix.Mount("ramfs", other, "ramfs", 0, ""); err != nil {
		return err
	}
	defer func() { _ = unix.Unmount(other, unix.MNT_DETACH) }()
	for _, target := range []string{overlay, namespace, other} {
		_, before, err := readCurrentMountTopology()
		if err != nil {
			return err
		}
		var selected mountEntry
		for _, entry := range before {
			if entry.mountPoint == target {
				selected = entry
			}
		}
		if selected.id == 0 {
			return errors.New("administrative fixture mount missing")
		}
		structural, err := structuralAncestors(before, map[int]bool{selected.parent: true})
		if err != nil {
			return err
		}
		if err := pruneAdministrativeMount(selected, before, nil); err == nil {
			return errors.New("prune admitted unproved parent mount")
		}
		if err := os.Chmod(root, 0777); err != nil {
			return err
		}
		refused := pruneAdministrativeMount(selected, before, structural)
		if err := os.Chmod(root, 0700); err != nil {
			return err
		}
		if refused == nil {
			return errors.New("prune admitted caller-writable parent")
		}
		_, unchanged, err := readCurrentMountTopology()
		if err != nil || !sameMountEpoch(before, unchanged, nil) {
			return errors.New("refused prune changed topology")
		}
		if err := pruneAdministrativeMount(selected, before, structural); err != nil {
			return err
		}
		_, after, err := readCurrentMountTopology()
		if err != nil || !sameMountEpoch(before, after, map[int]bool{selected.id: true}) {
			return errors.New("administrative prune changed unexpected topology")
		}
	}
	return nil
}

// checkInaccessibleChildBelowClosedParent mounts a non-structural, root-only
// parent directory with a child mount of a different filesystem type beneath
// it (matching e.g. tracefs below 0700 debugfs). The caller cannot traverse
// the parent to reach the child, so preparation must detach the inaccessible
// mount without refusing startup or importing it into the private view.
func checkInaccessibleChildBelowClosedParent(directory string, generation *Generation, frame, origin *os.File) error {
	closedParent := filepath.Join(directory, "closed-parent")
	if err := os.Mkdir(closedParent, 0o755); err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(closedParent) }()
	if err := unix.Mount("tmpfs", closedParent, "tmpfs", 0, "mode=0700,size=1m"); err != nil {
		return err
	}
	defer func() { _ = unix.Unmount(closedParent, unix.MNT_DETACH) }()
	child := filepath.Join(closedParent, "tracing")
	if err := os.Mkdir(child, 0o755); err != nil {
		return err
	}
	if err := unix.Mount("ramfs", child, "ramfs", 0, ""); err != nil {
		return err
	}
	defer func() { _ = unix.Unmount(child, unix.MNT_DETACH) }()
	if err := os.WriteFile(filepath.Join(child, "secret"), []byte("inaccessible"), 0o600); err != nil {
		return err
	}

	raw, entries, err := readCurrentMountTopology()
	if err != nil {
		return err
	}
	structural := make(map[int]bool)
	var sourceIDs []int
	for _, entry := range entries {
		if entry.mountPoint != closedParent && !strings.HasPrefix(entry.mountPoint, closedParent+"/") {
			structural[entry.id] = true
			sourceIDs = append(sourceIDs, entry.id)
		}
	}
	opener, err := startMountSource(frame, origin, generation.Entry, raw)
	if err != nil {
		return err
	}
	defer opener.close()
	view := &preparedModuleView{plan: moduleViewPlan{source: raw, staging: raw, structural: sourceIDs}}
	defer view.close()
	if err := view.prepareInitialLeases(opener, entries, structural); err != nil {
		return err
	}
	if err := opener.finish(); err != nil {
		return err
	}
	if len(view.trees) != 1 || len(view.plan.initial) != 1 {
		return errors.New("expected only the visible closed parent lease, not its inaccessible child")
	}
	_, after, err := readCurrentMountTopology()
	if err != nil {
		return err
	}
	for _, entry := range after {
		if entry.mountPoint == closedParent || entry.mountPoint == child {
			return errors.New("inaccessible mount or its closed parent remained mounted after preparation")
		}
	}
	// Attach the leased parent and verify the inaccessible child mount was not
	// cloned into it.
	fd, err := unix.Dup(int(view.trees[0].Fd()))
	if err != nil {
		return err
	}
	attached, err := attachPreparedMount(1, closedParent, fd)
	if err != nil {
		_ = unix.Close(fd)
		return err
	}
	defer func() { _ = attached.detach() }()
	if _, err := os.Stat(filepath.Join(child, "secret")); !errors.Is(err, os.ErrNotExist) {
		return errors.New("inaccessible child mount remained reachable through leased parent")
	}
	return nil
}
