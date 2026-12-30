package portablepython

import (
	"bytes"
	"context"
	"errors"
	"io"
	"io/fs"
	"regexp"
	"sync"

	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/howl/shell"
	"github.com/lycaon/lycaon/internal/pythonruntime"
	w "github.com/tetratelabs/wazero/experimental/sys"
	"github.com/tetratelabs/wazero/sys"
)

// DatabaseAccess is what a run is granted of the chat's databases. Without
// Open it has none.
type DatabaseAccess struct {
	// Open admits the databases for one execution. A failure is the Fault of
	// what it returns.
	Open func(ctx context.Context, execution string) Databases
	// Help describes how to connect to one of them. It is empty for a database
	// this run cannot open now.
	Help func(ctx context.Context, namespace, basename string) (string, error)
}

// One per invocation. The mount has no host paths and a single duplex
// request descriptor, with only one bounded response in flight.
type workspaceDevice struct {
	w.UnimplementedFS
	session *workspaceSession
	mu      sync.Mutex
	active  *workspaceFile
	closed  bool
}

// attachWorkspace mounts the session's databases into inv, or returns nil when
// this run is not granted them or a local module would shadow their client.
func (s *Service) attachWorkspace(ctx context.Context, req ToolRequest, inv *pythonruntime.Invocation, latch *pythonruntime.StopLatch, observer pythonruntime.OperationObserver) *workspaceDevice {
	if req.Databases.Open == nil || !s.WorkspaceAvailable() || !workspaceImportFree(ctx, *inv) {
		return nil
	}
	device := &workspaceDevice{session: newWorkspaceSession(ctx, req.Databases.Open(ctx, inv.ExecutionID), latch, observer)}
	inv.ExtraSysMounts[pythonruntime.WorkspaceMount] = device
	inv.DatabaseNames = regexp.QuoteMeta(device.session.access.Namespace)
	if inv.DatabaseNames == "" {
		inv.DatabaseNames = enginepaths.DatabaseVariablePattern
	}
	inv.Workspace = workspaceSettlement{inv.Workspace, device}
	return device
}

// runWithWorkspace runs the guest and then closes its database mount, if any;
// a mount that does not close cleanly fails the run.
func (s *Service) runWithWorkspace(ctx context.Context, inv pythonruntime.Invocation, device *workspaceDevice) (_ *pythonruntime.ExecutionResult, err error) {
	if device != nil {
		defer func() { err = errors.Join(err, device.close(ctx)) }()
	}
	return s.runtime.Execute(ctx, inv)
}

func (d *workspaceDevice) OpenFile(name string, _ w.Oflag, _ fs.FileMode) (w.File, w.Errno) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.closed || !d.session.alive() {
		return nil, w.EACCES
	}
	switch name {
	case ".", "", "/":
		return workspaceDir{}, 0
	case "query", "/query":
		if d.active != nil {
			return nil, w.EACCES
		}
		release := func() {}
		// A refusal is small and must not need what could not be opened.
		if d.session.access.Fault == nil {
			var err error
			if release, err = d.session.access.Budget.Reserve(d.session.ctx, "", 8*workspaceResponse); err != nil {
				return nil, w.EACCES
			}
		}
		f := &workspaceFile{d: d, release: release}
		d.active = f
		return f, 0
	}
	return nil, w.ENOENT
}
func (d *workspaceDevice) Stat(name string) (sys.Stat_t, w.Errno) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.closed || !d.session.alive() {
		return sys.Stat_t{}, w.EACCES
	}
	switch name {
	case ".", "", "/":
		return workspaceDir{}.Stat()
	case "query", "/query":
		return sys.Stat_t{Dev: 5, Ino: 2, Mode: 0600, Nlink: 1}, 0
	}
	return sys.Stat_t{}, w.ENOENT
}
func (d *workspaceDevice) Lstat(name string) (sys.Stat_t, w.Errno) { return d.Stat(name) }
func (d *workspaceDevice) close(ctx context.Context) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.closed {
		return nil
	}
	d.closed = true
	defer d.session.cancel()
	if d.active != nil {
		d.active.clear()
	}
	s := d.session
	closeErr := s.closeReader()
	_, settleErr := s.records.End(ctx)
	if closeErr != nil || settleErr != nil || s.failed || s.usage.Requests != 0 && !s.valid() {
		return errors.Join(errWorkspace, settleErr)
	}
	return nil
}

// Retire database handles before the ordinary workspace decides whether
// the guest completed cleanly and may publish its staged file changes.
type workspaceSettlement struct {
	pythonruntime.WorkspaceAdapter
	device *workspaceDevice
}

func (a workspaceSettlement) Settle(ctx context.Context, clean bool) (*pythonruntime.SettlementReport, error) {
	err := a.device.close(ctx)
	report, settleErr := a.WorkspaceAdapter.Settle(ctx, clean && err == nil)
	return report, errors.Join(err, settleErr)
}

type workspaceDir struct{ w.UnimplementedFile }

func (workspaceDir) Dev() (uint64, w.Errno)    { return 5, 0 }
func (workspaceDir) Ino() (sys.Inode, w.Errno) { return 1, 0 }
func (workspaceDir) IsDir() (bool, w.Errno)    { return true, 0 }
func (workspaceDir) Stat() (sys.Stat_t, w.Errno) {
	return sys.Stat_t{Dev: 5, Ino: 1, Mode: fs.ModeDir | 0700, Nlink: 1}, 0
}
func (workspaceDir) Close() w.Errno { return 0 }

type workspaceFile struct {
	w.UnimplementedFile
	d        *workspaceDevice
	request  bytes.Buffer
	response []byte
	guard    *shell.Cursor
	isError  bool
	offset   int
	release  func()
}

func (f *workspaceFile) Dev() (uint64, w.Errno)    { return 5, 0 }
func (f *workspaceFile) Ino() (sys.Inode, w.Errno) { return 2, 0 }
func (f *workspaceFile) IsDir() (bool, w.Errno)    { return false, 0 }
func (f *workspaceFile) IsAppend() bool            { return false }
func (f *workspaceFile) SetAppend(bool) w.Errno    { return 0 }
func (f *workspaceFile) Stat() (sys.Stat_t, w.Errno) {
	f.d.mu.Lock()
	defer f.d.mu.Unlock()
	if !f.valid() {
		return sys.Stat_t{}, w.EACCES
	}
	var stat sys.Stat_t
	if !f.publish(func() error {
		stat = sys.Stat_t{Dev: 5, Ino: 2, Mode: 0600, Nlink: 1, Size: int64(len(f.response))}
		return nil
	}) {
		return sys.Stat_t{}, w.EACCES
	}
	return stat, 0
}
func (f *workspaceFile) valid() bool {
	return !f.d.closed && f.d.active == f && f.d.session.alive()
}
func (f *workspaceFile) clear() {
	f.request = bytes.Buffer{}
	f.response = nil
	f.guard = nil
	f.isError = false
	f.d.active = nil
	f.release()
	f.release = nil
}
func (f *workspaceFile) Close() w.Errno {
	f.d.mu.Lock()
	defer f.d.mu.Unlock()
	if f.d.active != f {
		return 0
	}
	valid := f.valid()
	f.clear()
	if !valid {
		return w.EACCES
	}
	return 0
}
func (f *workspaceFile) Write(p []byte) (int, w.Errno) {
	f.d.mu.Lock()
	defer f.d.mu.Unlock()
	if !f.valid() || f.response != nil {
		return 0, w.EACCES
	}
	if len(p) > workspaceRequest-f.request.Len() {
		f.clear()
		return 0, w.EINVAL
	}
	f.request.Write(p)
	return len(p), 0
}

//nolint:govet // Wazero's file contract returns a guest errno.
func (f *workspaceFile) Seek(offset int64, whence int) (int64, w.Errno) {
	f.d.mu.Lock()
	defer f.d.mu.Unlock()
	if !f.valid() {
		return 0, w.EACCES
	}
	if offset == 0 && whence == io.SeekCurrent {
		return int64(f.offset), 0
	}
	if offset != 0 || whence != io.SeekStart || f.response != nil {
		return 0, w.EINVAL
	}
	f.response, f.guard, f.isError = f.d.session.exchange(f.request.Bytes())
	return 0, 0
}
func (f *workspaceFile) Read(p []byte) (int, w.Errno) {
	f.d.mu.Lock()
	defer f.d.mu.Unlock()
	if !f.valid() || f.response == nil {
		return 0, w.EACCES
	}
	var n int
	send := func() error { n = copy(p, f.response[f.offset:]); f.offset += n; return nil }
	if !f.publish(send) {
		return 0, w.EACCES
	}
	return n, 0
}
func (f *workspaceFile) publish(send func() error) bool {
	if !f.isError && f.d.session.access.Validate(f.d.session.ctx) != nil {
		f.d.session.failed = true
		return false
	}
	if f.guard == nil {
		return send() == nil
	}
	err := f.guard.Guard(send)
	f.d.session.settle(err)
	return err == nil
}
