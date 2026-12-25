package fspath

import "golang.org/x/sys/unix"

// MountPoints lists where volumes are mounted, without asking any of them.
func MountPoints() ([]string, error) {
	count, err := unix.Getfsstat(nil, unix.MNT_NOWAIT)
	if err != nil {
		return nil, err
	}
	// Room for mounts that appear between the two calls.
	table := make([]unix.Statfs_t, count+8)
	if count, err = unix.Getfsstat(table, unix.MNT_NOWAIT); err != nil {
		return nil, err
	}
	points := make([]string, 0, count)
	for i := range table[:count] {
		points = append(points, unix.ByteSliceToString(table[i].Mntonname[:]))
	}
	return points, nil
}
