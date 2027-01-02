//go:build linux

package fuselinux

import (
	"encoding/binary"
	"errors"
	"io"
	"strconv"
	"syscall"

	"github.com/lycaon/lycaon/internal/layeredfs"
	"golang.org/x/sys/unix"
)

const fuseWriteInHeaderSize = 40

// openReplyFlags keeps the serving process from waiting on itself. A child it starts replaces
// inherited descriptors before exec while its fork holds a scheduler slot that a pending
// collection waits for. A FLUSH sent then could never be answered, because no goroutine of the
// server can run. The process's own opens therefore need no FLUSH: RELEASE drops their locks.
// Opens by other processes keep it, since POSIX locks end at any close of the file.
func openReplyFlags(callerTID uint32) uint32 {
	if callerTID == 0 {
		return 0
	}
	// The caller waits inside open, so its thread still exists.
	if err := unix.Access("/proc/self/task/"+strconv.FormatUint(uint64(callerTID), 10), unix.F_OK); err != nil {
		return 0
	}
	return fopenNoFlush
}

func (s *Server) opOpen(nodeID uint64, callerTID uint32, body []byte) ([]byte, int32) {
	if len(body) < 8 {
		return nil, -int32(syscall.EINVAL)
	}
	if nodeID == pollProbeNodeID {
		return pollProbeOpenOut(), 0
	}
	rel, ok := s.nodes.resolveNodeRel(nodeID)
	if !ok {
		return nil, -int32(syscall.ENOENT)
	}
	rawFlags := binary.LittleEndian.Uint32(body[0:4])
	openFlags := translateOpenFlags(rawFlags)
	mutating := openFlags != layeredfs.OpenReadOnly
	if mutating {
		if errno := s.gate.enter(); errno != 0 {
			return nil, errno
		}
		defer s.gate.leave()
		if s.cfg.OnMutationHook != nil {
			s.cfg.OnMutationHook(fuseOpOpen, rel)
		}
	}
	qp := s.qpath(rel)
	hid, attr, err := s.core.Open(qp, openFlags, 0o644)
	if err != nil {
		return nil, mapFUSEErrno(err)
	}
	s.nodes.refreshNode(nodeID, attr)
	fh := uint64(hid)
	s.nodes.storeOpenHandle(fh, openHandleEntry{
		hid:      hid,
		fuseID:   nodeID,
		rel:      cleanFuseRel(rel),
		writable: openFlags&(layeredfs.OpenWriteOnly|layeredfs.OpenReadWrite) != 0,
	})
	out := make([]byte, 16)
	binary.LittleEndian.PutUint64(out[0:8], fh)
	binary.LittleEndian.PutUint32(out[8:12], openReplyFlags(callerTID))
	return out, 0
}

func (s *Server) opCreate(nodeID uint64, callerTID uint32, body []byte) ([]byte, int32) {
	if len(body) < 16 {
		return nil, -int32(syscall.EINVAL)
	}
	parentRel, ok := s.nodes.resolveNodeRel(nodeID)
	if !ok {
		return nil, -int32(syscall.ENOENT)
	}
	rawFlags := binary.LittleEndian.Uint32(body[0:4])
	rawMode := binary.LittleEndian.Uint32(body[4:8])
	name := cstr(body[16:])
	if name == "" {
		return nil, -int32(syscall.EINVAL)
	}
	childRel := joinRel(parentRel, name)
	qp := s.qpath(childRel)
	openFlags := translateOpenFlags(rawFlags) | layeredfs.OpenCreate
	if openFlags&(layeredfs.OpenWriteOnly|layeredfs.OpenReadWrite) == 0 {
		openFlags |= layeredfs.OpenReadWrite
	}
	hid, attr, err := s.core.Open(qp, openFlags, fromPOSIXMode(rawMode))
	if err != nil {
		return nil, mapFUSEErrno(err)
	}
	fn := s.nodes.acquireNode(childRel, attr)
	fh := uint64(hid)
	s.nodes.storeOpenHandle(fh, openHandleEntry{
		hid:      hid,
		fuseID:   fn.fuseID,
		rel:      cleanFuseRel(childRel),
		writable: true,
	})
	entryBytes := encodeEntryOut(s, fn.fuseID, fn.ino, attr)
	out := make([]byte, len(entryBytes)+16)
	copy(out, entryBytes)
	binary.LittleEndian.PutUint64(out[len(entryBytes):len(entryBytes)+8], fh)
	binary.LittleEndian.PutUint32(out[len(entryBytes)+8:len(entryBytes)+12], openReplyFlags(callerTID))
	return out, 0
}

// opRead and opWrite act only on the object the descriptor holds. Falling back to its path
// would hide the error and could reach a different file that took the same name.
func (s *Server) opRead(body []byte) ([]byte, int32) {
	if len(body) < 24 {
		return nil, -int32(syscall.EINVAL)
	}
	h, ok := s.nodes.lookupHandle(binary.LittleEndian.Uint64(body[0:8]))
	if !ok || h.isDir || h.hid == 0 {
		return nil, -int32(syscall.EBADF)
	}
	offset := int64(binary.LittleEndian.Uint64(body[8:16]))
	size := int(binary.LittleEndian.Uint32(body[16:20]))
	if size <= 0 {
		return nil, 0
	}
	buf := make([]byte, size)
	n, err := s.core.ReadHandle(h.hid, buf, offset)
	if err != nil && !errors.Is(err, io.EOF) {
		return nil, mapFUSEErrno(err)
	}
	return buf[:n], 0
}

func (s *Server) opWrite(body []byte) ([]byte, int32) {
	if len(body) < fuseWriteInHeaderSize {
		return nil, -int32(syscall.EINVAL)
	}
	h, ok := s.nodes.lookupHandle(binary.LittleEndian.Uint64(body[0:8]))
	if !ok || h.isDir || h.hid == 0 {
		return nil, -int32(syscall.EBADF)
	}
	offset := int64(binary.LittleEndian.Uint64(body[8:16]))
	size := int(binary.LittleEndian.Uint32(body[16:20]))
	if len(body) < fuseWriteInHeaderSize+size {
		size = len(body) - fuseWriteInHeaderSize
	}
	if h.rel != "" {
		s.nodes.recordDirtyRel(h.rel)
	}
	n, err := s.core.WriteHandle(h.hid, body[fuseWriteInHeaderSize:fuseWriteInHeaderSize+size], offset)
	if err != nil {
		return nil, mapFUSEErrno(err)
	}
	out := make([]byte, 8)
	binary.LittleEndian.PutUint32(out[0:4], uint32(n))
	return out, 0
}

func (s *Server) opFlush(nodeID uint64, body []byte) ([]byte, int32) {
	if len(body) < 8 {
		return nil, -int32(syscall.EINVAL)
	}
	fh := binary.LittleEndian.Uint64(body[0:8])
	if len(body) >= 24 {
		lockOwner := binary.LittleEndian.Uint64(body[16:24])
		h, _ := s.nodes.lookupHandle(fh)
		s.locks.releasePOSIXForOwner(nodeID, h.fuseID, lockOwner)
	}
	return nil, 0
}

func (s *Server) opRelease(nodeID uint64, body []byte) ([]byte, int32) {
	if len(body) < 8 {
		return nil, -int32(syscall.EINVAL)
	}
	fh := binary.LittleEndian.Uint64(body[0:8])
	var releaseFlags uint32
	var lockOwner uint64
	if len(body) >= 16 {
		releaseFlags = binary.LittleEndian.Uint32(body[12:16])
	}
	if len(body) >= 24 {
		lockOwner = binary.LittleEndian.Uint64(body[16:24])
	}
	h, ok := s.nodes.takeHandle(fh)
	targetNode := h.fuseID
	if targetNode == 0 {
		targetNode = nodeID
	}
	s.locks.releaseForHandle(fh, targetNode, releaseFlags, lockOwner)
	if ok && !h.isDir && h.hid != 0 {
		_ = s.core.CloseHandle(h.hid)
	}
	return nil, 0
}

func (s *Server) opOpendir(nodeID uint64) ([]byte, int32) {
	rel, ok := s.nodes.resolveNodeRel(nodeID)
	if !ok {
		return nil, -int32(syscall.ENOENT)
	}
	attr, err := s.core.LstatAttrs(s.qpath(rel))
	if err != nil {
		return nil, mapFUSEErrno(err)
	}
	if !attr.Mode.IsDir() {
		return nil, -int32(syscall.ENOTDIR)
	}
	s.nodes.mu.Lock()
	fh := s.nodes.nextDirFH
	s.nodes.nextDirFH++
	s.nodes.mu.Unlock()
	s.nodes.storeOpenHandle(fh, openHandleEntry{fuseID: nodeID, rel: cleanFuseRel(rel), isDir: true})
	out := make([]byte, 16)
	binary.LittleEndian.PutUint64(out[0:8], fh)
	return out, 0
}

// opReaddir serves one directory stream from a snapshot taken when the stream starts or rewinds.
// Offsets index that snapshot, so removing an entry mid-listing cannot make another one skip.
func (s *Server) opReaddir(nodeID uint64, body []byte) ([]byte, int32) {
	if len(body) < 24 {
		return nil, -int32(syscall.EINVAL)
	}
	fh := binary.LittleEndian.Uint64(body[0:8])
	offset := int(binary.LittleEndian.Uint64(body[8:16]))
	maxSize := int(binary.LittleEndian.Uint32(body[16:20]))
	s.nodes.mu.RLock()
	all, cached := s.nodes.dirSnapshots[fh]
	s.nodes.mu.RUnlock()
	if offset == 0 || !cached {
		var errno int32
		all, errno = s.snapshotDirectory(nodeID, fh)
		if errno != 0 {
			return nil, errno
		}
	}
	if offset < 0 || offset >= len(all) {
		return nil, 0
	}
	var out []byte
	for idx := offset; idx < len(all); idx++ {
		d := all[idx]
		nameLen := len(d.name)
		recLen := (24 + nameLen + 7) &^ 7
		if len(out)+recLen > maxSize {
			break
		}
		rec := make([]byte, recLen)
		binary.LittleEndian.PutUint64(rec[0:8], d.ino)
		binary.LittleEndian.PutUint64(rec[8:16], uint64(idx+1))
		binary.LittleEndian.PutUint32(rec[16:20], uint32(nameLen))
		binary.LittleEndian.PutUint32(rec[20:24], d.typ)
		copy(rec[24:], d.name)
		out = append(out, rec...)
	}
	return out, 0
}

// opReaddirplus is opReaddir with each entry's attributes. Every entry it returns with a node
// gives the kernel a reference, which the kernel later returns by FORGET; an entry is acquired only
// once its record fits in the reply.
func (s *Server) opReaddirplus(nodeID uint64, body []byte) ([]byte, int32) {
	if len(body) < 24 {
		return nil, -int32(syscall.EINVAL)
	}
	fh := binary.LittleEndian.Uint64(body[0:8])
	offset := int(binary.LittleEndian.Uint64(body[8:16]))
	maxSize := int(binary.LittleEndian.Uint32(body[16:20]))
	s.nodes.mu.RLock()
	all, cached := s.nodes.dirSnapshots[fh]
	s.nodes.mu.RUnlock()
	if offset == 0 || !cached {
		var errno int32
		all, errno = s.snapshotDirectory(nodeID, fh)
		if errno != 0 {
			return nil, errno
		}
	}
	if offset < 0 || offset >= len(all) {
		return nil, 0
	}
	parentRel, ok := s.nodes.resolveNodeRel(nodeID)
	if !ok {
		h, hok := s.nodes.lookupHandle(fh)
		if !hok {
			return nil, -int32(syscall.ENOENT)
		}
		parentRel = h.rel
	}
	var out []byte
	for idx := offset; idx < len(all); idx++ {
		d := all[idx]
		recLen := 128 + ((24 + len(d.name) + 7) &^ 7)
		if len(out)+recLen > maxSize {
			break
		}
		rec := make([]byte, recLen)
		ino := d.ino
		if d.name != "." && d.name != ".." {
			childRel := joinRel(parentRel, d.name)
			// An entry gone since the snapshot keeps its place without a node, as for a plain listing.
			if attr, err := s.core.LstatAttrs(s.qpath(childRel)); err == nil {
				fn := s.nodes.acquireNode(childRel, attr)
				copy(rec[:128], encodeEntryOut(s, fn.fuseID, fn.ino, attr))
				ino = fn.ino
			}
		}
		dirent := rec[128:]
		binary.LittleEndian.PutUint64(dirent[0:8], ino)
		binary.LittleEndian.PutUint64(dirent[8:16], uint64(idx+1))
		binary.LittleEndian.PutUint32(dirent[16:20], uint32(len(d.name)))
		binary.LittleEndian.PutUint32(dirent[20:24], d.typ)
		copy(dirent[24:], d.name)
		out = append(out, rec...)
	}
	s.wakeEvictor()
	return out, 0
}

func (s *Server) snapshotDirectory(nodeID, fh uint64) ([]rawDirent, int32) {
	rel, ok := s.nodes.resolveNodeRel(nodeID)
	if !ok {
		if h, hok := s.nodes.lookupHandle(fh); hok && h.rel != "" {
			rel, ok = h.rel, true
		}
	}
	if !ok {
		return nil, -int32(syscall.ENOENT)
	}
	entries, err := s.core.ReadDir(s.qpath(rel))
	if err != nil {
		return nil, mapFUSEErrno(err)
	}
	selfIno := fuseRootID
	if self, ok := s.nodes.nodeIno(nodeID); ok {
		selfIno = self
	}
	all := make([]rawDirent, 0, len(entries)+2)
	all = append(all,
		rawDirent{ino: selfIno, typ: syscall.DT_DIR, name: "."},
		rawDirent{ino: fuseRootID, typ: syscall.DT_DIR, name: ".."},
	)
	// READDIR gives the kernel no reference, so listing must create no nodes.
	for _, e := range entries {
		all = append(all, rawDirent{ino: s.nodes.direntIno(e), typ: direntType(e.Mode), name: e.Name})
	}
	s.nodes.mu.Lock()
	s.nodes.dirSnapshots[fh] = all
	s.nodes.mu.Unlock()
	return all, 0
}

func (s *Server) opReleasedir(body []byte) ([]byte, int32) {
	if len(body) < 8 {
		return nil, -int32(syscall.EINVAL)
	}
	fh := binary.LittleEndian.Uint64(body[0:8])
	s.nodes.takeHandle(fh)
	return nil, 0
}
