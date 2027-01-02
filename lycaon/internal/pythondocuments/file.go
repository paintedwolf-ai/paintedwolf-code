package pythondocuments

import (
	"errors"
	"io"
	"io/fs"
	"math"
	"sync"
	"time"

	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/pythonruntime"
)

// overlayFile implements pythonruntime.GuestFile over a byte-oriented
// overlayNode. Multiple open handles to the same path share the underlying
// overlayNode while maintaining independent offsets and close state.
type overlayFile struct {
	adapter          *OverlayAdapter
	node             *overlayNode
	flags            pythonruntime.OpenFlags
	readOpID         string
	parentOpID       string
	writeOriginFrame *pythonruntime.DeclaredFrame
	readText         *Text // what the file held when it was opened only for reading
	currentOrigins   func() evidence.ExternalContent

	mu     sync.Mutex
	offset int64
	closed bool
}

var (
	_ pythonruntime.GuestFile        = (*overlayFile)(nil)
	_ pythonruntime.MeteredGuestFile = (*overlayFile)(nil)
)

func (f *overlayFile) canRead() bool {
	if f.flags&pythonruntime.OpenRead != 0 {
		return true
	}
	// If neither OpenRead nor OpenWrite is set, default to readable.
	return f.flags&pythonruntime.OpenWrite == 0
}

func (f *overlayFile) canWrite() bool {
	return f.flags&(pythonruntime.OpenWrite|pythonruntime.OpenAppend) != 0
}

func (f *overlayFile) textLocked() *Text {
	if f.readText != nil {
		return f.readText
	}
	return f.node.text
}

func (f *overlayFile) sizeLocked() int64 {
	if text := f.textLocked(); text != nil {
		return text.Size()
	}
	return int64(len(f.node.data))
}

func (f *overlayFile) Read(p []byte) (int, pythonruntime.Errno) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.closed || !f.canRead() {
		return 0, pythonruntime.ErrnoEBADF
	}
	f.node.mu.Lock()
	if f.node.kind == nodeDir {
		f.node.mu.Unlock()
		return 0, pythonruntime.ErrnoEISDIR
	}
	if len(p) == 0 {
		f.node.mu.Unlock()
		return 0, pythonruntime.ErrnoSuccess
	}
	if f.offset >= f.sizeLocked() {
		f.node.mu.Unlock()
		return 0, pythonruntime.ErrnoSuccess
	}
	start := f.offset
	var n int
	if text := f.textLocked(); text != nil {
		var err error
		if n, err = text.ReadAt(p, start); err != nil && !errors.Is(err, io.EOF) {
			f.node.mu.Unlock()
			return 0, pythonruntime.ErrnoEIO
		}
	} else {
		n = copy(p, f.node.data[start:])
	}
	f.offset += int64(n)
	f.node.mu.Unlock()

	if n > 0 && f.readOpID != "" && f.adapter != nil && f.adapter.evidence != nil {
		f.adapter.evidence.RecordDocumentReadBytes(f.readOpID, ByteRange{
			Start: start,
			End:   start + int64(n),
		}, p[:n])
	}
	return n, pythonruntime.ErrnoSuccess
}

func reserveGrowth(curSize, unloaded, end int64, reserve func(int64) bool) pythonruntime.Errno {
	var growth int64
	if end > curSize {
		growth = end - curSize
	}
	if growth > math.MaxInt64-unloaded {
		return pythonruntime.ErrnoEACCES
	}
	delta := unloaded + growth
	if reserve != nil && delta > 0 && !reserve(delta) {
		return pythonruntime.ErrnoEACCES
	}
	if end > math.MaxInt {
		return pythonruntime.ErrnoEACCES
	}
	return pythonruntime.ErrnoSuccess
}

func (f *overlayFile) Write(p []byte) (int, pythonruntime.Errno) {
	return f.WriteMetered(p, nil)
}

func (f *overlayFile) WriteMetered(p []byte, reserve func(int64) bool) (int, pythonruntime.Errno) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.closed || !f.canWrite() {
		return 0, pythonruntime.ErrnoEBADF
	}
	f.node.mu.Lock()
	if f.node.kind == nodeDir {
		f.node.mu.Unlock()
		return 0, pythonruntime.ErrnoEISDIR
	}
	if len(p) == 0 {
		f.node.mu.Unlock()
		return 0, pythonruntime.ErrnoSuccess
	}
	curSize := f.node.size()
	var unloaded int64
	if f.node.text != nil {
		unloaded = f.node.text.Size()
	}
	start := f.offset
	if f.flags&pythonruntime.OpenAppend != 0 {
		start = curSize
	}
	if int64(len(p)) > math.MaxInt64-start {
		f.node.mu.Unlock()
		return 0, pythonruntime.ErrnoEACCES
	}
	end := start + int64(len(p))
	if errno := reserveGrowth(curSize, unloaded, end, reserve); errno != pythonruntime.ErrnoSuccess {
		f.node.mu.Unlock()
		return 0, errno
	}
	oldText, errno := f.node.load()
	if errno != pythonruntime.ErrnoSuccess {
		f.node.mu.Unlock()
		return 0, errno
	}
	f.offset = start
	if end > int64(len(f.node.data)) {
		grown := make([]byte, end)
		copy(grown, f.node.data)
		f.node.data = grown
	}
	n := copy(f.node.data[f.offset:], p)
	f.offset += int64(n)
	f.node.contentModified = true
	if n > 0 && f.currentOrigins != nil {
		f.node.origin.Add(f.currentOrigins())
		f.node.originTracked = true
	}
	f.node.modTime = f.adapter.now().UTC()
	f.node.mtimeExplicit = false
	if f.node.writeOriginFrame == nil && f.writeOriginFrame != nil {
		f.node.writeOriginFrame = f.writeOriginFrame
	}
	if f.node.parentOpID == "" && f.parentOpID != "" {
		f.node.parentOpID = f.parentOpID
	}
	target := f.node.target
	f.node.mu.Unlock()

	if target.Namespace == pythonruntime.NamespaceWorkspace || oldText != nil {
		f.adapter.mu.Lock()
		f.adapter.releaseTextLocked(oldText)
		if target.Namespace == pythonruntime.NamespaceWorkspace {
			f.node.mutationSeq = f.adapter.allocSeqLocked()
			f.adapter.recordOverlayEventLocked(f.parentOpID, pythonruntime.WorkspaceWrite, target, nil, int64(n), f.writeOriginFrame)
		}
		f.adapter.mu.Unlock()
	}
	return n, pythonruntime.ErrnoSuccess
}

func (f *overlayFile) SeekGuest(offset int64, whence int) (int64, pythonruntime.Errno) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.closed {
		return 0, pythonruntime.ErrnoEBADF
	}
	var base int64
	switch whence {
	case io.SeekStart:
		base = 0
	case io.SeekCurrent:
		base = f.offset
	case io.SeekEnd:
		f.node.mu.Lock()
		base = f.sizeLocked()
		f.node.mu.Unlock()
	default:
		return 0, pythonruntime.ErrnoEINVAL
	}
	if offset > 0 && base > math.MaxInt64-offset {
		return 0, pythonruntime.ErrnoEINVAL
	}
	next := base + offset
	if next < 0 {
		return 0, pythonruntime.ErrnoEINVAL
	}
	f.offset = next
	return f.offset, pythonruntime.ErrnoSuccess
}

// resizeLocked changes the node's staged size to size, reserving and reading
// only the prefix of any unloaded backing Text that stays (min(text.Size(), size)).
// At size == 0 nothing is reserved or read and any unloaded Text is returned
// for release.
func (n *overlayNode) resizeLocked(size int64, reserve func(int64) bool) (*Text, pythonruntime.Errno) {
	if size < 0 {
		return nil, pythonruntime.ErrnoEINVAL
	}
	curSize := n.size()
	var keepUnloaded int64
	if n.text != nil {
		keepUnloaded = min(n.text.Size(), size)
	}
	if errno := reserveGrowth(curSize, keepUnloaded, size, reserve); errno != pythonruntime.ErrnoSuccess {
		return nil, errno
	}
	if n.text != nil {
		old := n.text
		if size == 0 {
			n.data, n.text = nil, nil
			return old, pythonruntime.ErrnoSuccess
		}
		buf := make([]byte, size)
		if keepUnloaded > 0 {
			got, err := old.ReadAt(buf[:keepUnloaded], 0)
			if err != nil && !errors.Is(err, io.EOF) {
				return nil, pythonruntime.ErrnoEIO
			}
			if int64(got) != keepUnloaded {
				return nil, pythonruntime.ErrnoEIO
			}
		}
		n.data, n.text = buf, nil
		return old, pythonruntime.ErrnoSuccess
	}
	curLen := int64(len(n.data))
	if size < curLen {
		n.data = append([]byte(nil), n.data[:size]...)
	} else if size > curLen {
		grown := make([]byte, size)
		copy(grown, n.data)
		n.data = grown
	}
	return nil, pythonruntime.ErrnoSuccess
}

func (f *overlayFile) Truncate(size int64) pythonruntime.Errno {
	return f.TruncateMetered(size, nil)
}

func (f *overlayFile) TruncateMetered(size int64, reserve func(int64) bool) pythonruntime.Errno {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.closed || !f.canWrite() {
		return pythonruntime.ErrnoEBADF
	}
	if size < 0 {
		return pythonruntime.ErrnoEINVAL
	}
	f.node.mu.Lock()
	if f.node.kind == nodeDir {
		f.node.mu.Unlock()
		return pythonruntime.ErrnoEISDIR
	}
	oldText, errno := f.node.resizeLocked(size, reserve)
	if errno != pythonruntime.ErrnoSuccess {
		f.node.mu.Unlock()
		return errno
	}
	f.node.contentModified = true
	if f.currentOrigins != nil {
		if size == 0 {
			f.node.keptHostContent = false
			f.node.origin = f.currentOrigins().Clone()
		} else {
			f.node.origin.Add(f.currentOrigins())
		}
		f.node.originTracked = true
	}
	f.node.modTime = f.adapter.now().UTC()
	f.node.mtimeExplicit = false
	if f.node.parentOpID == "" && f.parentOpID != "" {
		f.node.parentOpID = f.parentOpID
	}
	target := f.node.target
	f.node.mu.Unlock()

	if target.Namespace == pythonruntime.NamespaceWorkspace || oldText != nil {
		f.adapter.mu.Lock()
		f.adapter.releaseTextLocked(oldText)
		if target.Namespace == pythonruntime.NamespaceWorkspace {
			f.node.mutationSeq = f.adapter.allocSeqLocked()
			f.adapter.recordOverlayEventLocked(f.parentOpID, "truncate", target, nil, size, f.writeOriginFrame)
		}
		f.adapter.mu.Unlock()
	}
	return pythonruntime.ErrnoSuccess
}

// Sync flushes guest staging durability only; host publication occurs strictly
// when the program ends cleanly.
func (f *overlayFile) Sync() pythonruntime.Errno {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.closed {
		return pythonruntime.ErrnoEBADF
	}
	f.node.mu.Lock()
	target := f.node.target
	size := f.node.size()
	f.node.mu.Unlock()

	if target.Namespace == pythonruntime.NamespaceWorkspace {
		f.adapter.mu.Lock()
		f.adapter.recordOverlayEventLocked(f.parentOpID, "flush", target, nil, size, f.writeOriginFrame)
		f.adapter.mu.Unlock()
	}
	return pythonruntime.ErrnoSuccess
}

func (f *overlayFile) Stat() (pythonruntime.StatInfo, pythonruntime.Errno) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.closed {
		return pythonruntime.StatInfo{}, pythonruntime.ErrnoEBADF
	}
	f.node.mu.Lock()
	info := nodeStatInfoLocked(f.node)
	if f.node.kind == nodeFile {
		info.Size = f.sizeLocked()
	}
	f.node.mu.Unlock()
	return info, pythonruntime.ErrnoSuccess
}

func (f *overlayFile) Close() pythonruntime.Errno {
	f.mu.Lock()
	if f.closed {
		f.mu.Unlock()
		return pythonruntime.ErrnoEBADF
	}
	f.closed = true
	f.mu.Unlock()

	f.node.mu.Lock()
	target := f.node.target
	size := f.node.size()
	f.node.mu.Unlock()

	f.adapter.mu.Lock()
	if f.readText != nil {
		f.adapter.releaseTextLocked(f.readText)
		f.readText = nil
	}
	if target.Namespace == pythonruntime.NamespaceWorkspace {
		if f.canWrite() {
			f.adapter.recordOverlayEventLocked(f.parentOpID, "close", target, nil, size, f.writeOriginFrame)
		}
		f.node.openHandles--
		if f.node.openHandles <= 0 {
			k := f.adapter.mounts.canonicalKey(target)
			dropText := false
			if ro, ok := f.adapter.readObjects[k]; ok && ro == f.node {
				delete(f.adapter.readObjects, k)
				dropText = true
			} else if ov, ok := f.adapter.overlay[k]; ok && ov == f.node {
				ov.mu.Lock()
				inPlace := ov.host != nil && ov.lazyHostTarget == nil && !ov.materialized &&
					f.adapter.mounts.canonicalKey(*ov.host) == k &&
					cleanRelPath(ov.host.RelPath) == cleanRelPath(ov.target.RelPath)
				unchanged := inPlace && !ov.createdInOverlay && !ov.contentModified && !ov.metadataModified
				ov.mu.Unlock()
				if unchanged {
					delete(f.adapter.overlay, k)
					dropText = true
				}
			} else if f.node.unlinked {
				dropText = true
			}
			f.node.mu.Lock()
			oldText := f.node.text
			if dropText {
				f.node.text = nil
			}
			f.node.mu.Unlock()
			f.adapter.releaseTextLocked(oldText)
		}
	}
	f.adapter.mu.Unlock()
	return pythonruntime.ErrnoSuccess
}

// nullGuestFile implements pythonruntime.GuestFile for /dev/null.
type nullGuestFile struct {
	target pythonruntime.CanonicalTarget
	now    func() time.Time
	mu     sync.Mutex
	closed bool
}

func (n *nullGuestFile) Read([]byte) (int, pythonruntime.Errno) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.closed {
		return 0, pythonruntime.ErrnoEBADF
	}
	return 0, pythonruntime.ErrnoSuccess
}

func (n *nullGuestFile) Write(p []byte) (int, pythonruntime.Errno) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.closed {
		return 0, pythonruntime.ErrnoEBADF
	}
	return len(p), pythonruntime.ErrnoSuccess
}

func (n *nullGuestFile) SeekGuest(int64, int) (int64, pythonruntime.Errno) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.closed {
		return 0, pythonruntime.ErrnoEBADF
	}
	return 0, pythonruntime.ErrnoSuccess
}

func (n *nullGuestFile) Truncate(int64) pythonruntime.Errno {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.closed {
		return pythonruntime.ErrnoEBADF
	}
	return pythonruntime.ErrnoSuccess
}

func (n *nullGuestFile) Sync() pythonruntime.Errno {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.closed {
		return pythonruntime.ErrnoEBADF
	}
	return pythonruntime.ErrnoSuccess
}

func (n *nullGuestFile) Stat() (pythonruntime.StatInfo, pythonruntime.Errno) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.closed {
		return pythonruntime.StatInfo{}, pythonruntime.ErrnoEBADF
	}
	return pythonruntime.StatInfo{
		Target:  n.target,
		Name:    "null",
		Mode:    fs.ModeDevice | fs.ModeCharDevice | 0o666,
		ModTime: n.now().UTC(),
	}, pythonruntime.ErrnoSuccess
}

func (n *nullGuestFile) Close() pythonruntime.Errno {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.closed {
		return pythonruntime.ErrnoEBADF
	}
	n.closed = true
	return pythonruntime.ErrnoSuccess
}
