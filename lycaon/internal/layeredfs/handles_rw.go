package layeredfs

import (
	"errors"
	"io"
	"os"
	"syscall"
	"time"
)

// ReadHandle reads bytes from an open handle at the specified offset.
// Handles remain valid across rename and open-unlink until closed or the view is released.
func (c *Core) ReadHandle(hid HandleID, p []byte, offset int64) (int, error) {
	if err := c.barrier.enterOp(); err != nil {
		return 0, err
	}
	defer c.barrier.leaveOp()
	return readHandleAdmitted(c, hid, p, offset)
}

func readHandleAdmitted(c *Core, hid HandleID, p []byte, offset int64) (int, error) {
	c.mu.Lock()
	h, node, err := validateHandleLocked(c, hid, false)
	if err != nil {
		c.mu.Unlock()
		return 0, err
	}
	h.refs++
	file := h.file
	roReader := h.roReader
	qpath := h.qpath
	openEpochBoot, openEpochVal, hasOpenEpoch := h.openEpochBoot, h.openEpochVal, h.hasOpenEpoch
	layer := LayerPrivate
	nodeID, gen := h.nodeID, h.gen
	if node != nil {
		nodeID, gen = node.id, node.gen
	} else if h.layer != "" {
		layer = h.layer
	} else {
		layer = LayerTrunk
	}
	c.mu.Unlock()
	defer func() { _ = releaseHandleRef(c, h) }()

	var opened *openedObject
	var startEpochBoot string
	var startEpochVal uint64
	var hasEpoch bool
	if layer == LayerTrunk && c.cfg.ObservationSink != nil {
		readBoot, readVal, hasReadEpoch := snapshotWatchEpoch(c, qpath.RootID)
		startEpochBoot, startEpochVal, hasEpoch = olderWatchEpoch(openEpochBoot, openEpochVal, hasOpenEpoch, readBoot, readVal, hasReadEpoch)
		opened = statOpenedObject(roReader)
	}
	var n int
	if file != nil {
		n, err = file.ReadAt(p, offset)
	} else if roReader != nil {
		n, err = roReader.ReadAt(p, offset)
	} else {
		return 0, syscall.EBADF
	}
	if n > 0 && errors.Is(err, io.EOF) {
		err = nil
	}
	if n > 0 {
		ev := ObservationEvent{
			Path:             qpath,
			Layer:            layer,
			NodeID:           nodeID,
			Generation:       gen,
			Kind:             ObserveRead,
			Size:             int64(n),
			WatchEpochBootID: startEpochBoot,
			WatchEpochValue:  startEpochVal,
			HasWatchEpoch:    hasEpoch,
		}
		opened.describe(&ev)
		emitObservation(c, ev)
	}
	return n, err
}

// WriteHandle writes bytes to an open handle at the specified offset.
// Conflicting writes, appends, and truncates on the same node are serialized through commit.
func (c *Core) WriteHandle(hid HandleID, data []byte, offset int64) (int, error) {
	if err := c.barrier.enterMutation(); err != nil {
		return 0, err
	}
	defer c.endMutation()
	return writeHandleAdmitted(c, hid, data, offset)
}

func writeHandleAdmitted(c *Core, hid HandleID, data []byte, offset int64) (int, error) {
	c.mu.Lock()
	h, node, err := validateHandleLocked(c, hid, true)
	if err != nil {
		c.mu.Unlock()
		return 0, err
	}
	h.refs++
	qpath := h.qpath
	appendMode := h.flags&OpenAppend != 0
	c.mu.Unlock()
	defer func() { _ = releaseHandleRef(c, h) }()

	if len(data) == 0 {
		return 0, nil
	}

	if appendMode && c.cfg.FaultHooks != nil && c.cfg.FaultHooks.BeforeAppendLock != nil {
		c.cfg.FaultHooks.BeforeAppendLock(qpath, data)
	}

	node.flags.ioMu.Lock()
	defer node.flags.ioMu.Unlock()

	c.mu.Lock()
	if _, _, vErr := validateHandleLocked(c, hid, true); vErr != nil {
		c.mu.Unlock()
		return 0, vErr
	}
	writeOffset := offset
	if appendMode {
		writeOffset = node.size
	}
	qpath = h.qpath
	file := h.file
	c.mu.Unlock()

	n, wErr := writeBackingAt(c, qpath, file, data, writeOffset)
	if n > 0 {
		c.mu.Lock()
		contentWrittenLocked(c, node, max(node.size, writeOffset+int64(n)))
		recordJournalLocked(c, JournalOpWrite, h.qpath, nil, node, int64(n))
		c.mu.Unlock()
	}
	return n, wErr
}

// contentWrittenLocked records new content. Setuid and setgid were granted to the content before it.
func contentWrittenLocked(c *Core, node *privateNode, size int64) {
	now := time.Now()
	node.size, node.mtime, node.ctime = size, now, now
	node.writes++
	node.knownSHA = ""
	if stripped := node.mode &^ (os.ModeSetuid | os.ModeSetgid); stripped != node.mode {
		node.mode = stripped
		c.state.noteNode(node.id)
	}
	node.flags.contentChanged = true
	if node.flags.backingPath != "" {
		markDirtyBackingFileLocked(c, node.flags.backingPath)
	}
}

func writeBackingAt(c *Core, qpath QualifiedPath, file *os.File, data []byte, offset int64) (int, error) {
	if c.cfg.FaultHooks != nil && c.cfg.FaultHooks.WriteAtFunc != nil {
		return c.cfg.FaultHooks.WriteAtFunc(qpath, file, data, offset)
	}
	return file.WriteAt(data, offset)
}

// StatHandle returns current attributes for the object bound to hid, even if renamed or unlinked.
func (c *Core) StatHandle(hid HandleID) (EntryAttr, error) {
	if err := c.barrier.enterOp(); err != nil {
		return EntryAttr{}, err
	}
	defer c.barrier.leaveOp()
	return statHandleAdmitted(c, hid)
}

func statHandleAdmitted(c *Core, hid HandleID) (EntryAttr, error) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	h, node, err := validateHandleLocked(c, hid, false)
	if err != nil {
		return EntryAttr{}, err
	}
	if node != nil {
		return nodeToAttrLocked(node), nil
	}
	if h.roReader != nil {
		if osH, ok := h.roReader.(*osFileReadHandle); ok && osH.file != nil {
			info, sErr := osH.file.Stat()
			if sErr != nil {
				return EntryAttr{}, sErr
			}
			layer := h.layer
			if layer == "" {
				layer = LayerTrunk
			}
			return EntryAttr{
				NodeID:     h.nodeID,
				Generation: h.gen,
				Layer:      layer,
				Kind:       EntryRegular,
				Mode:       info.Mode(),
				Size:       info.Size(),
				ModTime:    info.ModTime(),
				ATime:      info.ModTime(),
				CTime:      info.ModTime(),
				Nlink:      1,
			}, nil
		}
	}
	return EntryAttr{}, ErrStaleHandle
}

// SyncHandle answers a client's fsync or COMMIT. Bytes are already in the backing file, where they
// survive an engine exit. Stable storage is reached at the checkpoint barrier, not per request.
func (c *Core) SyncHandle(hid HandleID) error {
	if err := c.barrier.enterOp(); err != nil {
		return err
	}
	defer c.barrier.leaveOp()
	return syncHandleAdmitted(c, hid)
}

func syncHandleAdmitted(c *Core, hid HandleID) error {
	c.mu.Lock()
	h, node, err := validateHandleLocked(c, hid, false)
	if err != nil {
		c.mu.Unlock()
		return err
	}
	hasFile := h.file != nil || (node != nil && h.roReader != nil)
	c.mu.Unlock()

	if !hasFile {
		return nil
	}
	return runJournalSyncHook(c, "handle_sync")
}

// CloseHandle closes and retires an open handle.
func (c *Core) CloseHandle(hid HandleID) error {
	if err := c.barrier.enterOp(); err != nil {
		return err
	}
	defer c.barrier.leaveOp()
	return closeHandleAdmitted(c, hid)
}

func closeHandleAdmitted(c *Core, hid HandleID) error {
	c.mu.Lock()
	if c.state.released {
		c.mu.Unlock()
		return ErrViewReleased
	}
	h, ok := c.state.handles[hid]
	if !ok || h.closed {
		c.mu.Unlock()
		return ErrStaleHandle
	}
	h.closed = true
	delete(c.state.handles, hid)
	c.mu.Unlock()
	return releaseHandleRef(c, h)
}

func releaseHandleRef(c *Core, h *openHandle) error {
	c.mu.Lock()
	h.refs--
	if h.refs > 0 {
		c.mu.Unlock()
		return nil
	}
	node := c.state.nodesByID[h.nodeID]
	var unlinkOrphan string
	var workDirFD = -1
	if node != nil && node.flags.unlinked && !hasOpenHandlesForNodeLocked(c, node.id) {
		if _, unrecorded := c.state.pendingNodes[node.id]; unrecorded {
			c.state.orphanBacking(node)
		} else if c.backing.workDirFile != nil {
			unlinkOrphan, workDirFD = node.flags.backingName, int(c.backing.workDirFile.Fd())
		}
		reclaimNodeLocked(c, node)
	}
	c.mu.Unlock()

	var closeErr error
	if h.file != nil {
		closeErr = h.file.Close()
	}
	if h.roReader != nil {
		closeErr = h.roReader.Close()
	}
	if unlinkOrphan != "" && workDirFD >= 0 && node != nil {
		// The record that drops its last name may still be on its way into the log.
		c.wal.mu.Lock()
		c.wal.mu.Unlock() //nolint:staticcheck,gocritic // Waiting is the purpose.
		node.flags.ioMu.Lock()
		uErr := unlinkBackingFile(workDirFD, unlinkOrphan)
		node.flags.ioMu.Unlock()
		closeErr = errors.Join(closeErr, uErr)
	}
	return closeErr
}

func validateHandleLocked(c *Core, hid HandleID, requireWrite bool) (*openHandle, *privateNode, error) {
	if c.state.released {
		return nil, nil, ErrViewReleased
	}
	h, ok := c.state.handles[hid]
	if !ok || h.closed || h.viewID != c.cfg.ViewID {
		return nil, nil, ErrStaleHandle
	}
	if node, exists := c.state.nodesByID[h.nodeID]; exists {
		if node.gen != h.gen {
			return nil, nil, ErrStaleHandle
		}
		if requireWrite && !h.flags.hasWriteIntent() {
			return nil, nil, syscall.EBADF
		}
		return h, node, nil
	}
	if requireWrite {
		return nil, nil, ErrStaleHandle
	}
	return h, nil, nil
}

func hasOpenHandlesForNodeLocked(c *Core, nid NodeID) bool {
	for _, h := range c.state.handles {
		if !h.closed && h.nodeID == nid {
			return true
		}
	}
	return false
}
