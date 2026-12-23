package pythonruntime

import (
	"encoding/binary"
	"io"
	"io/fs"
	"math"

	experimentalsys "github.com/tetratelabs/wazero/experimental/sys"
	"github.com/tetratelabs/wazero/sys"
)

func (h *nativeWASIHost) getFD(fd uint32) (*nativeFD, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	e, ok := h.fds[fd]
	return e, ok
}

func (h *nativeWASIHost) handleFdPrestatGet(mem []byte, args []uint64) uint32 {
	if len(args) < 2 {
		return wasiErrnoInval
	}
	entry, ok := h.getFD(wasiWord(args[0]))
	if !ok || !entry.isPreopen {
		return wasiErrnoBadf
	}
	buf, ok := memSlice(mem, wasiWord(args[1]), 8)
	if !ok {
		return wasiErrnoFault
	}
	buf[0] = 0 // preopentype_dir
	buf[1], buf[2], buf[3] = 0, 0, 0
	nameLength := uint64(len(entry.mountName))
	if nameLength > math.MaxUint32 {
		return wasiErrnoInval
	}
	binary.LittleEndian.PutUint32(buf[4:8], uint32(nameLength))
	return wasiErrnoSuccess
}

func (h *nativeWASIHost) handleFdPrestatDirName(mem []byte, args []uint64) uint32 {
	if len(args) < 3 {
		return wasiErrnoInval
	}
	entry, ok := h.getFD(wasiWord(args[0]))
	if !ok || !entry.isPreopen {
		return wasiErrnoBadf
	}
	dst, ok := memSlice(mem, wasiWord(args[1]), wasiWord(args[2]))
	if !ok {
		return wasiErrnoFault
	}
	copy(dst, entry.mountName)
	return wasiErrnoSuccess
}

func (h *nativeWASIHost) handleFdFdstatGet(mem []byte, args []uint64) uint32 {
	if len(args) < 2 {
		return wasiErrnoInval
	}
	fd := wasiWord(args[0])
	buf, ok := memSlice(mem, wasiWord(args[1]), 24)
	if !ok {
		return wasiErrnoFault
	}
	clear(buf)
	if fd <= 2 {
		buf[0] = wasiFiletypeCharacterDevice
		binary.LittleEndian.PutUint64(buf[8:16], ^uint64(0))
		binary.LittleEndian.PutUint64(buf[16:24], ^uint64(0))
		return wasiErrnoSuccess
	}
	entry, ok := h.getFD(fd)
	if !ok {
		return wasiErrnoBadf
	}
	if entry.isDir {
		buf[0] = wasiFiletypeDirectory
	} else {
		buf[0] = wasiFiletypeRegularFile
	}
	binary.LittleEndian.PutUint16(buf[2:4], entry.fdflags)
	binary.LittleEndian.PutUint64(buf[8:16], ^uint64(0))
	binary.LittleEndian.PutUint64(buf[16:24], ^uint64(0))
	return wasiErrnoSuccess
}

func (h *nativeWASIHost) handleFdFdstatSetFlags(args []uint64) uint32 {
	if len(args) < 2 {
		return wasiErrnoInval
	}
	entry, ok := h.getFD(wasiWord(args[0]))
	if !ok {
		return wasiErrnoBadf
	}
	flags := wasiWord(args[1])
	if flags > math.MaxUint16 {
		return wasiErrnoInval
	}
	entry.fdflags = uint16(flags)
	return wasiErrnoSuccess
}

func writeFilestat(mem []byte, ptr uint32, st sys.Stat_t) bool {
	buf, ok := memSlice(mem, ptr, 64)
	if !ok {
		return false
	}
	clear(buf)
	binary.LittleEndian.PutUint64(buf[0:8], st.Dev)
	binary.LittleEndian.PutUint64(buf[8:16], st.Ino)
	ft := wasiFiletypeRegularFile
	switch {
	case st.Mode&fs.ModeDir != 0:
		ft = wasiFiletypeDirectory
	case st.Mode&fs.ModeSymlink != 0:
		ft = wasiFiletypeSymbolicLink
	case st.Mode&fs.ModeCharDevice != 0:
		ft = wasiFiletypeCharacterDevice
	}
	buf[16] = ft
	nlink := st.Nlink
	if nlink == 0 {
		nlink = 1
	}
	binary.LittleEndian.PutUint64(buf[24:32], nlink)
	binary.LittleEndian.PutUint64(buf[32:40], wasiTimestamp(st.Size))
	binary.LittleEndian.PutUint64(buf[40:48], wasiTimestamp(st.Atim))
	binary.LittleEndian.PutUint64(buf[48:56], wasiTimestamp(st.Mtim))
	binary.LittleEndian.PutUint64(buf[56:64], wasiTimestamp(st.Ctim))
	return true
}

func (h *nativeWASIHost) handleFdFilestatGet(mem []byte, args []uint64) uint32 {
	if len(args) < 2 {
		return wasiErrnoInval
	}
	fd := wasiWord(args[0])
	ptr := wasiWord(args[1])
	if fd <= 2 {
		st := sys.Stat_t{Mode: fs.ModeCharDevice | 0o666, Nlink: 1}
		if !writeFilestat(mem, ptr, st) {
			return wasiErrnoFault
		}
		return wasiErrnoSuccess
	}
	entry, ok := h.getFD(fd)
	if !ok {
		return wasiErrnoBadf
	}
	var (
		st    sys.Stat_t
		errno experimentalsys.Errno
	)
	if entry.file != nil {
		st, errno = entry.file.Stat()
	} else {
		st, errno = entry.fs.Stat(entry.relPath)
	}
	if errno != 0 {
		return sysErrnoToWASI(errno)
	}
	if !writeFilestat(mem, ptr, st) {
		return wasiErrnoFault
	}
	return wasiErrnoSuccess
}

func (h *nativeWASIHost) handleFdFilestatSetSize(args []uint64) uint32 {
	if len(args) < 2 {
		return wasiErrnoInval
	}
	entry, ok := h.getFD(wasiWord(args[0]))
	if !ok || entry.file == nil {
		return wasiErrnoBadf
	}
	size := args[1]
	if size > math.MaxInt64 {
		return wasiErrnoInval
	}
	return sysErrnoToWASI(entry.file.Truncate(int64(size)))
}

func (h *nativeWASIHost) handleFdFilestatSetTimes(args []uint64) uint32 {
	if len(args) < 4 {
		return wasiErrnoInval
	}
	entry, ok := h.getFD(wasiWord(args[0]))
	if !ok {
		return wasiErrnoBadf
	}
	atim, mtim, validTimes := resolveWASITimesChecked(h.clock, wasiDuration(args[1]).Nanoseconds(), wasiDuration(args[2]).Nanoseconds(), wasiWord(args[3]))
	if !validTimes {
		return wasiErrnoInval
	}
	if entry.file != nil {
		return sysErrnoToWASI(entry.file.Utimens(atim, mtim))
	}
	if entry.fs != nil {
		if ufs, ok := entry.fs.(utimensFollowFS); ok {
			return sysErrnoToWASI(ufs.UtimensWithFollow(entry.relPath, atim, mtim, false))
		}
		return sysErrnoToWASI(entry.fs.Utimens(entry.relPath, atim, mtim))
	}
	return wasiErrnoBadf
}

func (h *nativeWASIHost) handleFdClose(args []uint64) uint32 {
	if len(args) < 1 {
		return wasiErrnoInval
	}
	fd := wasiWord(args[0])
	if fd <= 2 {
		return wasiErrnoSuccess
	}
	h.mu.Lock()
	entry, ok := h.fds[fd]
	if ok && !entry.isPreopen {
		delete(h.fds, fd)
	}
	h.mu.Unlock()
	if !ok {
		return wasiErrnoBadf
	}
	if entry.isPreopen {
		return wasiErrnoSuccess
	}
	if entry.file != nil {
		return sysErrnoToWASI(entry.file.Close())
	}
	return wasiErrnoSuccess
}

func (h *nativeWASIHost) handleFdSync(args []uint64, dataOnly bool) uint32 {
	if len(args) < 1 {
		return wasiErrnoInval
	}
	entry, ok := h.getFD(wasiWord(args[0]))
	if !ok || entry.file == nil {
		return wasiErrnoBadf
	}
	if dataOnly {
		return sysErrnoToWASI(entry.file.Datasync())
	}
	return sysErrnoToWASI(entry.file.Sync())
}

func addWASIBytes(total *uint32, count int, limit uint32) bool {
	if count < 0 || uint64(count) > uint64(limit) || uint64(count) > uint64(math.MaxUint32-*total) {
		return false
	}
	*total += uint32(count) // #nosec G115 -- Checked against the buffer and remaining ABI capacity.
	return true
}

func (h *nativeWASIHost) handleFdRead(mem []byte, args []uint64) uint32 {
	if len(args) < 4 {
		return wasiErrnoInval
	}
	fd := wasiWord(args[0])
	iovsPtr := wasiWord(args[1])
	iovsLen := wasiWord(args[2])
	nreadPtr := wasiWord(args[3])

	iovs, ok := memElements(mem, iovsPtr, iovsLen, 8)
	if !ok {
		return wasiErrnoFault
	}
	var total uint32
	for i := uint32(0); i < iovsLen; i++ {
		bufPtr := binary.LittleEndian.Uint32(iovs[i*8 : i*8+4])
		bufLen := binary.LittleEndian.Uint32(iovs[i*8+4 : i*8+8])
		if bufLen == 0 {
			continue
		}
		dst, ok := memSlice(mem, bufPtr, bufLen)
		if !ok {
			return wasiErrnoFault
		}
		if fd == 0 {
			n, err := h.stdin.Read(dst)
			if !addWASIBytes(&total, n, bufLen) {
				return wasiErrnoIO
			}
			if err != nil && err != io.EOF {
				return wasiErrnoIO
			}
			if n < int(bufLen) || err == io.EOF {
				break
			}
			continue
		}
		entry, ok := h.getFD(fd)
		if !ok || entry.file == nil {
			return wasiErrnoBadf
		}
		n, errno := entry.file.Read(dst)
		if !addWASIBytes(&total, n, bufLen) {
			return wasiErrnoIO
		}
		if errno != 0 {
			return sysErrnoToWASI(errno)
		}
		if n < int(bufLen) {
			break
		}
	}
	if !putU32(mem, nreadPtr, total) {
		return wasiErrnoFault
	}
	return wasiErrnoSuccess
}

func (h *nativeWASIHost) handleFdPread(mem []byte, args []uint64) uint32 {
	if len(args) < 5 {
		return wasiErrnoInval
	}
	entry, ok := h.getFD(wasiWord(args[0]))
	if !ok || entry.file == nil {
		return wasiErrnoBadf
	}
	iovsPtr := wasiWord(args[1])
	iovsLen := wasiWord(args[2])
	start := args[3]
	if start > math.MaxInt64 {
		return wasiErrnoInval
	}
	offset := int64(start)
	nreadPtr := wasiWord(args[4])

	iovs, ok := memElements(mem, iovsPtr, iovsLen, 8)
	if !ok {
		return wasiErrnoFault
	}
	var total uint32
	for i := uint32(0); i < iovsLen; i++ {
		bufPtr := binary.LittleEndian.Uint32(iovs[i*8 : i*8+4])
		bufLen := binary.LittleEndian.Uint32(iovs[i*8+4 : i*8+8])
		if bufLen == 0 {
			continue
		}
		dst, ok := memSlice(mem, bufPtr, bufLen)
		if !ok {
			return wasiErrnoFault
		}
		if offset > math.MaxInt64-int64(total) {
			return wasiErrnoInval
		}
		n, errno := entry.file.Pread(dst, offset+int64(total))
		if !addWASIBytes(&total, n, bufLen) {
			return wasiErrnoIO
		}
		if errno != 0 {
			return sysErrnoToWASI(errno)
		}
		if n < int(bufLen) {
			break
		}
	}
	if !putU32(mem, nreadPtr, total) {
		return wasiErrnoFault
	}
	return wasiErrnoSuccess
}

func (h *nativeWASIHost) handleFdWrite(mem []byte, args []uint64) uint32 {
	if len(args) < 4 {
		return wasiErrnoInval
	}
	fd := wasiWord(args[0])
	iovsPtr := wasiWord(args[1])
	iovsLen := wasiWord(args[2])
	nwrittenPtr := wasiWord(args[3])

	iovs, ok := memElements(mem, iovsPtr, iovsLen, 8)
	if !ok {
		return wasiErrnoFault
	}
	var total uint32
	for i := uint32(0); i < iovsLen; i++ {
		bufPtr := binary.LittleEndian.Uint32(iovs[i*8 : i*8+4])
		bufLen := binary.LittleEndian.Uint32(iovs[i*8+4 : i*8+8])
		if bufLen == 0 {
			continue
		}
		src, ok := memSlice(mem, bufPtr, bufLen)
		if !ok {
			return wasiErrnoFault
		}
		if fd == 1 || fd == 2 {
			w := h.stdout
			if fd == 2 {
				w = h.stderr
			}
			n, err := w.Write(src)
			if !addWASIBytes(&total, n, bufLen) {
				return wasiErrnoIO
			}
			if err != nil {
				return wasiErrnoIO
			}
			continue
		}
		entry, ok := h.getFD(fd)
		if !ok || entry.file == nil {
			return wasiErrnoBadf
		}
		n, errno := entry.file.Write(src)
		if !addWASIBytes(&total, n, bufLen) {
			return wasiErrnoIO
		}
		if errno != 0 {
			return sysErrnoToWASI(errno)
		}
	}
	if !putU32(mem, nwrittenPtr, total) {
		return wasiErrnoFault
	}
	return wasiErrnoSuccess
}

func (h *nativeWASIHost) handleFdPwrite(mem []byte, args []uint64) uint32 {
	if len(args) < 5 {
		return wasiErrnoInval
	}
	entry, ok := h.getFD(wasiWord(args[0]))
	if !ok || entry.file == nil {
		return wasiErrnoBadf
	}
	iovsPtr := wasiWord(args[1])
	iovsLen := wasiWord(args[2])
	start := args[3]
	if start > math.MaxInt64 {
		return wasiErrnoInval
	}
	offset := int64(start)
	nwrittenPtr := wasiWord(args[4])

	iovs, ok := memElements(mem, iovsPtr, iovsLen, 8)
	if !ok {
		return wasiErrnoFault
	}
	var total uint32
	for i := uint32(0); i < iovsLen; i++ {
		bufPtr := binary.LittleEndian.Uint32(iovs[i*8 : i*8+4])
		bufLen := binary.LittleEndian.Uint32(iovs[i*8+4 : i*8+8])
		if bufLen == 0 {
			continue
		}
		src, ok := memSlice(mem, bufPtr, bufLen)
		if !ok {
			return wasiErrnoFault
		}
		if offset > math.MaxInt64-int64(total) {
			return wasiErrnoInval
		}
		n, errno := entry.file.Pwrite(src, offset+int64(total))
		if !addWASIBytes(&total, n, bufLen) {
			return wasiErrnoIO
		}
		if errno != 0 {
			return sysErrnoToWASI(errno)
		}
	}
	if !putU32(mem, nwrittenPtr, total) {
		return wasiErrnoFault
	}
	return wasiErrnoSuccess
}

// A signed Wasm i64 occupies the same callback slot as an unsigned i64.
func signedWASI64(slot uint64) int64 {
	return int64(slot) // #nosec G115 -- Preserve the sign encoded by the guest ABI.
}

func (h *nativeWASIHost) handleFdSeek(mem []byte, args []uint64) uint32 {
	if len(args) < 4 {
		return wasiErrnoInval
	}
	fd := wasiWord(args[0])
	if fd <= 2 {
		return wasiErrnoSpipe
	}
	entry, ok := h.getFD(fd)
	if !ok || entry.file == nil {
		return wasiErrnoBadf
	}
	pos, errno := entry.file.Seek(signedWASI64(args[1]), int(wasiWord(args[2])))
	if errno != 0 {
		return sysErrnoToWASI(errno)
	}
	if !putU64(mem, wasiWord(args[3]), wasiTimestamp(pos)) {
		return wasiErrnoFault
	}
	return wasiErrnoSuccess
}

func (h *nativeWASIHost) handleFdTell(mem []byte, args []uint64) uint32 {
	if len(args) < 2 {
		return wasiErrnoInval
	}
	fd := wasiWord(args[0])
	if fd <= 2 {
		return wasiErrnoSpipe
	}
	entry, ok := h.getFD(fd)
	if !ok || entry.file == nil {
		return wasiErrnoBadf
	}
	pos, errno := entry.file.Seek(0, io.SeekCurrent)
	if errno != 0 {
		return sysErrnoToWASI(errno)
	}
	if !putU64(mem, wasiWord(args[1]), wasiTimestamp(pos)) {
		return wasiErrnoFault
	}
	return wasiErrnoSuccess
}

func (h *nativeWASIHost) handleFdReaddir(mem []byte, args []uint64) uint32 {
	if len(args) < 5 {
		return wasiErrnoInval
	}
	entry, ok := h.getFD(wasiWord(args[0]))
	if !ok || !entry.isDir {
		return wasiErrnoBadf
	}
	bufPtr := wasiWord(args[1])
	bufLen := wasiWord(args[2])
	cookie := args[3]
	usedPtr := wasiWord(args[4])

	buf, ok := memSlice(mem, bufPtr, bufLen)
	if !ok {
		return wasiErrnoFault
	}
	if cookie == 0 || !entry.dirLoaded {
		var f experimentalsys.File
		var needClose bool
		if entry.file != nil {
			f = entry.file
		} else {
			opened, errno := entry.fs.OpenFile(entry.relPath, experimentalsys.O_RDONLY|experimentalsys.O_DIRECTORY, 0)
			if errno != 0 {
				return sysErrnoToWASI(errno)
			}
			f = opened
			needClose = true
		}
		entries, errno := f.Readdir(-1)
		if needClose {
			_ = f.Close()
		}
		if errno != 0 {
			return sysErrnoToWASI(errno)
		}
		entry.dirEntries = entries
		entry.dirLoaded = true
	}

	var used uint32
	if cookie >= uint64(len(entry.dirEntries)) {
		if !putU32(mem, usedPtr, 0) {
			return wasiErrnoFault
		}
		return wasiErrnoSuccess
	}
	for idx := cookie; idx < uint64(len(entry.dirEntries)); idx++ {
		de := entry.dirEntries[idx]
		nameBytes := []byte(de.Name)
		nameSize := uint64(len(nameBytes))
		if nameSize > math.MaxUint32 {
			return wasiErrnoInval
		}
		nameLength := uint32(nameSize)
		var hdr [24]byte
		binary.LittleEndian.PutUint64(hdr[0:8], idx+1)
		binary.LittleEndian.PutUint64(hdr[8:16], de.Ino)
		binary.LittleEndian.PutUint32(hdr[16:20], nameLength)
		ft := wasiFiletypeRegularFile
		if de.Type&fs.ModeDir != 0 {
			ft = wasiFiletypeDirectory
		} else if de.Type&fs.ModeSymlink != 0 {
			ft = wasiFiletypeSymbolicLink
		}
		hdr[20] = ft

		if bufLen-used < 24 {
			copy(buf[used:], hdr[:bufLen-used])
			used = bufLen
			break
		}
		copy(buf[used:used+24], hdr[:])
		used += 24
		if bufLen-used < nameLength {
			copy(buf[used:], nameBytes[:bufLen-used])
			used = bufLen
			break
		}
		copy(buf[used:used+nameLength], nameBytes)
		used += nameLength
	}
	if !putU32(mem, usedPtr, used) {
		return wasiErrnoFault
	}
	return wasiErrnoSuccess
}
