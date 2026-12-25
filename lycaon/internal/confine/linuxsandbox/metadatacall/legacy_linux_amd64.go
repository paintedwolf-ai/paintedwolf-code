package metadatacall

import "golang.org/x/sys/unix"

func addLegacy(all map[uint32]entry) {
	all[unix.SYS_CHMOD] = entry{mode, path, setMode, 0}
	all[unix.SYS_CHOWN] = entry{owner, path, setOwner, 0}
	all[unix.SYS_LCHOWN] = entry{owner, link, setOwner, 0}
	all[unix.SYS_UTIME] = entry{times, path, setUtimbuf, 0}
	all[unix.SYS_UTIMES] = entry{times, path, setTimeval, 0}
	all[unix.SYS_FUTIMESAT] = entry{times, at, setTimeval, 0}
}
