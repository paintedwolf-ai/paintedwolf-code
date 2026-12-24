package portablepython

import (
	"bytes"
	"context"
	"errors"
	"io"
	"io/fs"
	"sync"

	"github.com/lycaon/lycaon/internal/howl/shell"
	"github.com/lycaon/lycaon/internal/pythondocuments"
	"github.com/lycaon/lycaon/internal/pythonruntime"
	w "github.com/tetratelabs/wazero/experimental/sys"
	"github.com/tetratelabs/wazero/sys"
)

// DatabaseAccess is what a run is granted of the chat's databases. Without
// Open it has none.
type DatabaseAccess struct {
	// Open admits the databases for one execution.
	Open func(ctx context.Context, execution string) (Databases, error)
	// Help describes how to connect to one of them.
	Help func(ctx context.Context, namespace, basename string, writable bool) (string, error)
}

// One per invocation. The mount has no host paths and a single duplex
// request descriptor, with only one bounded response in flight.
type workspaceDevice struct {
	w.UnimplementedFS
	session *workspaceSession
	mu      sync.Mutex
	active  *workspaceFile
	closed  bool
	// databases is the typed outcome of staged changes, set at settlement.
	databases *DatabaseSettlement
}

// runWithWorkspace runs the guest and then closes its database mount, if any;
// a mount that does not close cleanly fails the run. Closing settles saved
// work, so it runs under ctx, which a stopped guest does not cancel.
func (s *Service) runWithWorkspace(ctx, guest context.Context, inv pythonruntime.Invocation, device *workspaceDevice) (_ *pythonruntime.ExecutionResult, err error) {
	if device != nil {
		defer func() { err = errors.Join(err, device.close(ctx)) }()
	}
	return s.runtime.Execute(guest, inv)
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
		release, err := d.session.access.Budget.Reserve(d.session.ctx, "", 8*workspaceResponse)
		if err != nil {
			return nil, w.EACCES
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
	_, err := d.settleWithOverlay(context.WithoutCancel(ctx), false, nil)
	return err
}

// settleWithOverlay closes the connections, then settles the staged databases
// and the files the program changed.
func (d *workspaceDevice) settleWithOverlay(ctx context.Context, clean bool, overlay *pythondocuments.OverlayAdapter) (*pythonruntime.SettlementReport, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.closed {
		return nil, nil
	}
	d.closed = true
	defer d.session.cancel()
	if d.active != nil {
		d.active.clear()
	}
	s := d.session
	closeErr := s.closeConnections()
	// Record changes that wait for the end of the run do not depend on whether
	// the staged databases and files can be saved.
	_, recordErr := s.records.End(ctx)
	failed := closeErr != nil || s.failed || s.usage.Requests != 0 && !s.valid()
	// A program may catch a refused copy and carry on. What it staged before or
	// after that is discarded, as for a program that did not end cleanly.
	_, copyRefused := s.copyState.Refused()
	outcome, report, err := s.settleAll(ctx, clean && !failed && !copyRefused, overlay)
	err = errors.Join(err, recordErr)
	d.databases = outcome.withRecords(s.access.OperationID, s.records.Saved(), recordErr)
	if failed {
		return report, errors.Join(errWorkspace, err)
	}
	return report, err
}

// workspaceSettlement settles the workspace's files through the database device,
// so both end together.
type workspaceSettlement struct {
	pythonruntime.WorkspaceAdapter
	device *workspaceDevice
}

func (a workspaceSettlement) Settle(ctx context.Context, clean bool) (*pythonruntime.SettlementReport, error) {
	overlay, _ := a.WorkspaceAdapter.(*pythondocuments.OverlayAdapter)
	if overlay != nil {
		return a.device.settleWithOverlay(ctx, clean, overlay)
	}
	_, err := a.device.settleWithOverlay(ctx, clean, nil)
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
	// oversized marks a request past the limit. Its bytes are dropped and the
	// program gets the limit error in place of a reply.
	oversized bool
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
	if f.oversized || len(p) > workspaceRequest-f.request.Len() {
		f.oversized = true
		f.request = bytes.Buffer{}
		return len(p), 0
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
	if f.oversized {
		f.response = f.d.session.refuseOversized()
		return 0, 0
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
	if !f.isError && f.d.session.validate(f.d.session.ctx) != nil {
		f.d.session.failed = true
		return false
	}
	if f.guard == nil {
		return send() == nil
	}
	if f.guard.Guard(send) != nil {
		f.d.session.failed = true
		return false
	}
	return true
}
