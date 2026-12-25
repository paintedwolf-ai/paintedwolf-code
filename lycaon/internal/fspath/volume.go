package fspath

import (
	"cmp"
	"path/filepath"
	"slices"
)

// Volumes names the mounted volume of each path at or below one folder. It comes
// from the system's mount table, which answers for a volume that does not.
type Volumes struct {
	own string
	// inner are the mount points below the folder, deepest first.
	inner []string
}

// VolumesBelow reads the mounts at and below dir. Without a mount table every
// path counts as one volume.
func VolumesBelow(dir string) Volumes {
	points, err := MountPoints()
	if err != nil {
		return Volumes{own: string(filepath.Separator)}
	}
	return NewVolumes(points, dir)
}

// NewVolumes names the volumes at and below dir among the mounts at points.
func NewVolumes(points []string, dir string) Volumes {
	dir = filepath.Clean(dir)
	volumes := Volumes{own: cmp.Or(MountPointOf(points, dir), string(filepath.Separator))}
	for _, point := range points {
		if point != dir && pathWithinRoot(point, dir) {
			volumes.inner = append(volumes.inner, point)
		}
	}
	slices.SortFunc(volumes.inner, func(a, b string) int { return cmp.Compare(len(b), len(a)) })
	return volumes
}

// Of returns the mount point of path's volume.
func (v Volumes) Of(path string) string {
	for _, point := range v.inner {
		if pathWithinRoot(path, point) {
			return point
		}
	}
	return v.own
}

// MountPointOf returns the deepest of points at or above path, or "".
func MountPointOf(points []string, path string) string {
	deepest := ""
	for _, point := range points {
		if pathWithinRoot(path, point) && len(point) > len(deepest) {
			deepest = point
		}
	}
	return deepest
}
