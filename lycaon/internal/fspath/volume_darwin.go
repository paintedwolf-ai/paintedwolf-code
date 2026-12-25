//go:build darwin

package fspath

import (
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"unsafe"

	"golang.org/x/sys/unix"
)

// numberKeepingVolume returns the UUID of the mounted volume dev when its file
// system never gives a file number twice, and nothing for another volume.
func numberKeepingVolume(dev int32) (string, error) {
	mounted, err := mountedVolumes()
	if err != nil {
		return "", err
	}
	for i := range mounted {
		if mounted[i].Fsid.Val[0] != dev {
			continue
		}
		switch unix.ByteSliceToString(mounted[i].Fstypename[:]) {
		case "apfs", "hfs":
			return volumeUUID(unix.ByteSliceToString(mounted[i].Mntonname[:]))
		}
		return "", nil
	}
	return "", nil
}

func mountedVolumes() ([]unix.Statfs_t, error) {
	n, err := unix.Getfsstat(nil, unix.MNT_NOWAIT)
	for err == nil {
		// A full buffer may have cut the list short.
		mounted := make([]unix.Statfs_t, n+1)
		if n, err = unix.Getfsstat(mounted, unix.MNT_NOWAIT); err == nil && n < len(mounted) {
			return mounted[:n], nil
		}
	}
	return nil, fmt.Errorf("list mounted volumes: %w", err)
}

func volumeUUID(mount string) (string, error) {
	name, err := unix.BytePtrFromString(mount)
	if err != nil {
		return "", err
	}
	attrs := unix.Attrlist{Bitmapcount: 5, Volattr: unix.ATTR_VOL_INFO | unix.ATTR_VOL_UUID}
	var buf [20]byte
	// #nosec G103 -- getattrlist writes into the caller-owned attribute buffer.
	//nolint:staticcheck // x/sys has no getattrlist wrapper; identity must also work without cgo.
	_, _, errno := unix.Syscall6(unix.SYS_GETATTRLIST, uintptr(unsafe.Pointer(name)),
		uintptr(unsafe.Pointer(&attrs)), uintptr(unsafe.Pointer(&buf[0])), unsafe.Sizeof(buf), 0, 0)
	if errno != 0 {
		return "", fmt.Errorf("identify volume %s: %w", mount, errno)
	}
	if binary.NativeEndian.Uint32(buf[:4]) != uint32(len(buf)) {
		return "", fmt.Errorf("volume %s reports no identity", mount)
	}
	return hex.EncodeToString(buf[4:]), nil
}
