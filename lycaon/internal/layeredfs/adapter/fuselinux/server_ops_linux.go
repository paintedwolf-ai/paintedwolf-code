//go:build linux

package fuselinux

import (
	"encoding/binary"
	"syscall"
	"time"

	"github.com/lycaon/lycaon/internal/layeredfs"
	"golang.org/x/sys/unix"
)

const (
	fuseCapPOSIXLocks   = 1 << 1
	fuseCapAtomicOTrunc = 1 << 3
	fuseCapBigWrites    = 1 << 5
	fuseCapFlockLocks   = 1 << 10
	// The kernel lists with attributes, so a listing that stats every entry costs one request per batch.
	fuseCapDoReaddirplus   = 1 << 13
	fuseCapReaddirplusAuto = 1 << 14

	// The kernel sends no FLUSH when a descriptor of this open is closed.
	fopenNoFlush = 1 << 5

	fattrMode     = 1 << 0
	fattrUID      = 1 << 1
	fattrGID      = 1 << 2
	fattrSize     = 1 << 3
	fattrAtime    = 1 << 4
	fattrMtime    = 1 << 5
	fattrFH       = 1 << 6
	fattrAtimeNow = 1 << 7
	fattrMtimeNow = 1 << 8
)

func (s *Server) serveRequest(st *fuseRequestState, req []byte) {
	defer s.requests.unregister(st.unique)
	opcode := binary.LittleEndian.Uint32(req[4:8])
	nodeID := binary.LittleEndian.Uint64(req[16:24])
	callerTID := binary.LittleEndian.Uint32(req[32:36])
	body := req[fuseHeaderInSize:]

	var payload []byte
	var errno int32
	switch opcode {
	case fuseOpInit:
		payload, errno = s.opInit(body)
	case fuseOpLookup:
		payload, errno = s.opLookup(nodeID, body)
	case fuseOpGetattr:
		payload, errno = s.opGetattr(nodeID, body)
	case fuseOpReadlink:
		payload, errno = s.opReadlink(nodeID)
	case fuseOpOpen:
		payload, errno = s.opOpen(nodeID, callerTID, body)
	case fuseOpRead:
		payload, errno = s.opRead(body)
	case fuseOpStatfs:
		payload, errno = s.opStatfs()
	case fuseOpRelease:
		payload, errno = s.opRelease(nodeID, body)
	case fuseOpFsync:
		payload, errno = s.opFsync(body)
	case fuseOpFsyncdir:
		payload, errno = s.opFsyncdir()
	case fuseOpFlush:
		payload, errno = s.opFlush(nodeID, body)
	case fuseOpOpendir:
		payload, errno = s.opOpendir(nodeID)
	case fuseOpReaddir:
		payload, errno = s.opReaddir(nodeID, body)
	case fuseOpReaddirplus:
		payload, errno = s.opReaddirplus(nodeID, body)
	case fuseOpReleasedir:
		payload, errno = s.opReleasedir(body)
	case fuseOpGetxattr:
		payload, errno = s.opGetxattr(nodeID, body)
	case fuseOpListxattr:
		payload, errno = s.opListxattr(nodeID, body)
	case fuseOpGetlk:
		payload, errno = s.opGetlk(nodeID, body)
	case fuseOpSetlk, fuseOpSetlkw:
		payload, errno = s.opSetlk(st, nodeID, body)
	case fuseOpDestroy:
		payload, errno = nil, 0
	case fuseOpPoll:
		s.poll.requests.Add(1)
		payload, errno = pollUnsupported()
	case fuseOpSetattr, fuseOpSymlink, fuseOpMknod, fuseOpMkdir, fuseOpUnlink, fuseOpRmdir, fuseOpRename,
		fuseOpRename2, fuseOpLink, fuseOpWrite, fuseOpCreate, fuseOpSetxattr, fuseOpRemovexattr:
		payload, errno = s.dispatchMutatingOp(opcode, nodeID, callerTID, body)
	default:
		payload, errno = nil, -int32(syscall.ENOSYS)
	}
	_ = s.writeReply(st.unique, errno, payload)
}

func (s *Server) dispatchMutatingOp(opcode uint32, nodeID uint64, callerTID uint32, body []byte) ([]byte, int32) {
	if errno := s.gate.enter(); errno != 0 {
		return nil, errno
	}
	defer s.gate.leave()

	rel, _ := s.nodes.resolveNodeRel(nodeID)
	if rel != "" {
		s.nodes.recordDirtyRel(rel)
	}
	if s.cfg.OnMutationHook != nil {
		s.cfg.OnMutationHook(opcode, rel)
	}

	switch opcode {
	case fuseOpSetattr:
		return s.opSetattr(nodeID, body)
	case fuseOpSymlink:
		return s.opSymlink(nodeID, body)
	case fuseOpMknod:
		return s.opMknod(nodeID, body)
	case fuseOpMkdir:
		return s.opMkdir(nodeID, body)
	case fuseOpUnlink:
		return s.opUnlink(nodeID, body)
	case fuseOpRmdir:
		return s.opRmdir(nodeID, body)
	case fuseOpRename:
		return s.opRename(nodeID, body, false)
	case fuseOpRename2:
		return s.opRename(nodeID, body, true)
	case fuseOpLink:
		return s.opLink(nodeID, body)
	case fuseOpWrite:
		return s.opWrite(body)
	case fuseOpCreate:
		return s.opCreate(nodeID, callerTID, body)
	case fuseOpSetxattr:
		return s.opSetxattr(nodeID, body)
	default:
		return s.opRemovexattr(nodeID, body)
	}
}

// opInit pins the kernel ABI and grants only the wanted capabilities. Writeback caching and
// passthrough are never granted: they would let writes bypass first-mutation capture.
func (s *Server) opInit(body []byte) ([]byte, int32) {
	if len(body) < 16 {
		return nil, -int32(syscall.EINVAL)
	}
	kernelMajor := binary.LittleEndian.Uint32(body[0:4])
	kernelMinor := binary.LittleEndian.Uint32(body[4:8])
	if kernelMajor != FUSEProtocolMajor || kernelMinor < FUSEProtocolMinor {
		return nil, -int32(syscall.EPROTO)
	}
	maxReadahead := binary.LittleEndian.Uint32(body[8:12])
	granted := binary.LittleEndian.Uint32(body[12:16]) & uint32(fuseCapPOSIXLocks|fuseCapAtomicOTrunc|fuseCapBigWrites|fuseCapFlockLocks|fuseCapDoReaddirplus|fuseCapReaddirplusAuto)
	s.negotiated.Store(&NegotiatedProtocol{KernelMajor: kernelMajor, KernelMinor: kernelMinor, GrantedFlags: granted})
	out := make([]byte, 64)
	binary.LittleEndian.PutUint32(out[0:4], FUSEProtocolMajor)
	binary.LittleEndian.PutUint32(out[4:8], FUSEProtocolMinor)
	binary.LittleEndian.PutUint32(out[8:12], maxReadahead)
	binary.LittleEndian.PutUint32(out[12:16], granted)
	binary.LittleEndian.PutUint16(out[16:18], 64)
	binary.LittleEndian.PutUint16(out[18:20], 48)
	binary.LittleEndian.PutUint32(out[20:24], DefaultMaxWrite)
	binary.LittleEndian.PutUint32(out[24:28], 1)
	binary.LittleEndian.PutUint16(out[28:30], 32)
	return out, 0
}

func (s *Server) opLookup(nodeID uint64, body []byte) ([]byte, int32) {
	parentRel, ok := s.nodes.resolveNodeRel(nodeID)
	if !ok {
		return nil, -int32(syscall.ENOENT)
	}
	name := cstr(body)
	if name == "" {
		return nil, -int32(syscall.ENOENT)
	}
	if s.poll.active.Load() && nodeID == fuseRootID && name == pollProbeName {
		return encodeEntryOut(s, pollProbeNodeID, pollProbeNodeID, pollProbeAttr()), 0
	}
	childRel := joinRel(parentRel, name)
	attr, err := s.core.LstatAttrs(s.qpath(childRel))
	if err != nil {
		return nil, mapFUSEErrno(err)
	}
	fn := s.nodes.acquireNode(childRel, attr)
	s.wakeEvictor()
	return encodeEntryOut(s, fn.fuseID, fn.ino, attr), 0
}

func (s *Server) opGetattr(nodeID uint64, body []byte) ([]byte, int32) {
	if nodeID == pollProbeNodeID {
		return encodeAttrOut(s, pollProbeNodeID, pollProbeNodeID, pollProbeAttr()), 0
	}
	if rel, ok := s.nodes.resolveNodeRel(nodeID); ok {
		attr, err := s.core.LstatAttrs(s.qpath(rel))
		if err != nil {
			return nil, mapFUSEErrno(err)
		}
		return encodeAttrOut(s, nodeID, s.nodes.refreshNode(nodeID, attr), attr), 0
	}
	var fh uint64
	if len(body) >= 16 {
		fh = binary.LittleEndian.Uint64(body[8:16])
	}
	if h, ok := s.nodes.lookupOpenHandleForNode(fh, nodeID); ok && h.hid != 0 {
		attr, err := s.core.StatHandle(h.hid)
		if err != nil {
			return nil, mapFUSEErrno(err)
		}
		return encodeAttrOut(s, nodeID, s.nodes.refreshNode(nodeID, attr), attr), 0
	}
	return nil, -int32(syscall.ENOENT)
}

func (s *Server) opSetattr(nodeID uint64, body []byte) ([]byte, int32) {
	if len(body) < 88 {
		return nil, -int32(syscall.EINVAL)
	}
	valid := binary.LittleEndian.Uint32(body[0:4])
	req := layeredfs.SetAttrRequest{NoFollow: true}
	if valid&fattrUID != 0 {
		uid := binary.LittleEndian.Uint32(body[76:80])
		req.UID = &uid
	}
	if valid&fattrGID != 0 {
		gid := binary.LittleEndian.Uint32(body[80:84])
		req.GID = &gid
	}
	if valid&fattrSize != 0 {
		sz := int64(binary.LittleEndian.Uint64(body[16:24]))
		req.Size = &sz
	}
	if valid&fattrMode != 0 {
		mode := fromPOSIXMode(binary.LittleEndian.Uint32(body[68:72]))
		req.Mode = &mode
	}
	now := time.Now()
	if valid&(fattrAtime|fattrAtimeNow) != 0 {
		atime := now
		if valid&fattrAtime != 0 && valid&fattrAtimeNow == 0 {
			atime = time.Unix(int64(binary.LittleEndian.Uint64(body[32:40])), int64(binary.LittleEndian.Uint32(body[56:60])))
		}
		req.ATime = &atime
	}
	if valid&(fattrMtime|fattrMtimeNow) != 0 {
		mtime := now
		if valid&fattrMtime != 0 && valid&fattrMtimeNow == 0 {
			mtime = time.Unix(int64(binary.LittleEndian.Uint64(body[40:48])), int64(binary.LittleEndian.Uint32(body[60:64])))
		}
		req.MTime = &mtime
	}
	var attr layeredfs.EntryAttr
	var err error
	if rel, ok := s.nodes.resolveNodeRel(nodeID); ok {
		attr, err = s.core.SetAttr(s.qpath(rel), req)
	} else {
		attr, err = s.setAttrDetached(nodeID, valid, binary.LittleEndian.Uint64(body[8:16]), req)
	}
	if err != nil {
		return nil, mapFUSEErrno(err)
	}
	return encodeAttrOut(s, nodeID, s.nodes.refreshNode(nodeID, attr), attr), 0
}

// setAttrDetached serves a replaced or unlinked object. Its old name may now belong to another
// file, so it is reached by Core identity and never by path. An object still in a lower layer has
// no private identity to change: only the kernel's descriptor references it.
func (s *Server) setAttrDetached(nodeID uint64, valid uint32, fh uint64, req layeredfs.SetAttrRequest) (layeredfs.EntryAttr, error) {
	id, gen, ok := s.nodes.privateIdentity(nodeID)
	if !ok && valid&fattrFH != 0 {
		if h, held := s.nodes.lookupOpenHandleForNode(fh, nodeID); held && h.hid != 0 {
			if attr, err := s.core.StatHandle(h.hid); err == nil && attr.Layer == layeredfs.LayerPrivate {
				id, gen, ok = attr.NodeID, attr.Generation, true
			}
		}
	}
	if ok {
		return s.core.SetAttrNode(id, gen, req)
	}
	if valid&fattrFH != 0 {
		return layeredfs.EntryAttr{}, syscall.ESTALE
	}
	return layeredfs.EntryAttr{}, syscall.ENOENT
}

func (s *Server) opReadlink(nodeID uint64) ([]byte, int32) {
	rel, ok := s.nodes.resolveNodeRel(nodeID)
	if !ok {
		return nil, -int32(syscall.ENOENT)
	}
	target, err := s.core.Readlink(s.qpath(rel))
	if err != nil {
		return nil, mapFUSEErrno(err)
	}
	return []byte(target), 0
}

// opFsync reports what SyncHandle establishes: the bytes are in the backing file and any held
// write error has surfaced. fsync on any descriptor covers the file.
func (s *Server) opFsync(body []byte) ([]byte, int32) {
	if len(body) < 8 {
		return nil, -int32(syscall.EINVAL)
	}
	h, ok := s.nodes.lookupHandle(binary.LittleEndian.Uint64(body[0:8]))
	if !ok || h.isDir || h.hid == 0 {
		return nil, -int32(syscall.EBADF)
	}
	if err := s.core.SyncHandle(h.hid); err != nil {
		return nil, mapFUSEErrno(err)
	}
	return nil, 0
}

// opFsyncdir has nothing to do between checkpoints: the journal reaches storage at the barrier, and
// writing it here would cost hashing every private file for each directory a program syncs.
func (s *Server) opFsyncdir() ([]byte, int32) {
	return nil, 0
}

// opStatfs reports the storage that private writes actually consume.
func (s *Server) opStatfs() ([]byte, int32) {
	var st unix.Statfs_t
	if err := unix.Statfs(s.cfg.BackingDir, &st); err != nil {
		return nil, mapFUSEErrno(err)
	}
	out := make([]byte, 80)
	binary.LittleEndian.PutUint64(out[0:8], st.Blocks)
	binary.LittleEndian.PutUint64(out[8:16], st.Bfree)
	binary.LittleEndian.PutUint64(out[16:24], st.Bavail)
	binary.LittleEndian.PutUint64(out[24:32], st.Files)
	binary.LittleEndian.PutUint64(out[32:40], st.Ffree)
	binary.LittleEndian.PutUint32(out[40:44], uint32(st.Bsize))
	binary.LittleEndian.PutUint32(out[44:48], uint32(st.Namelen))
	binary.LittleEndian.PutUint32(out[48:52], uint32(st.Frsize))
	return out, 0
}
