package pythonruntime

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"path"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/lycaon/lycaon/internal/policycode"
	experimentalsys "github.com/tetratelabs/wazero/experimental/sys"
	"github.com/tetratelabs/wazero/sys"
)

// OflagToOpenFlags converts a wazero experimental/sys.Oflag bitmask into
// pythonruntime.OpenFlags.
func OflagToOpenFlags(flag experimentalsys.Oflag) OpenFlags {
	var out OpenFlags
	switch flag & 0x3 {
	case experimentalsys.O_WRONLY:
		out |= OpenWrite
	case experimentalsys.O_RDWR:
		out |= OpenRead | OpenWrite
	default:
		out |= OpenRead
	}
	if flag&experimentalsys.O_CREAT != 0 {
		out |= OpenCreate
	}
	if flag&experimentalsys.O_EXCL != 0 {
		out |= OpenExclusive
	}
	if flag&experimentalsys.O_TRUNC != 0 {
		out |= OpenTruncate
	}
	if flag&experimentalsys.O_APPEND != 0 {
		out |= OpenAppend
	}
	if flag&experimentalsys.O_DIRECTORY != 0 {
		out |= OpenDirectory
	}
	if flag&experimentalsys.O_NOFOLLOW != 0 {
		out |= OpenNoFollow
	}
	return out
}

// ErrnoToSys maps pythonruntime.Errno to wazero experimental/sys.Errno.
// ErrnoEXDEV maps to ENOTSUP and ErrnoENOSPC maps to EIO because wazero's
// experimental/sys.Errno subset omits EXDEV and ENOSPC.
func ErrnoToSys(e Errno) experimentalsys.Errno {
	switch e {
	case ErrnoSuccess:
		return 0
	case ErrnoENOENT:
		return experimentalsys.ENOENT
	case ErrnoEEXIST:
		return experimentalsys.EEXIST
	case ErrnoEACCES:
		return experimentalsys.EACCES
	case ErrnoEPERM:
		return experimentalsys.EPERM
	case ErrnoEISDIR:
		return experimentalsys.EISDIR
	case ErrnoENOTDIR:
		return experimentalsys.ENOTDIR
	case ErrnoEXDEV:
		return experimentalsys.ENOTSUP
	case ErrnoEINVAL:
		return experimentalsys.EINVAL
	case ErrnoEBADF:
		return experimentalsys.EBADF
	case ErrnoENOSPC:
		return experimentalsys.EIO
	case ErrnoEROFS:
		return experimentalsys.EROFS
	case ErrnoEIO:
		return experimentalsys.EIO
	default:
		return experimentalsys.EIO
	}
}

// SysToErrno maps wazero experimental/sys.Errno to pythonruntime.Errno.
func SysToErrno(e experimentalsys.Errno) Errno {
	switch e {
	case 0:
		return ErrnoSuccess
	case experimentalsys.ENOENT:
		return ErrnoENOENT
	case experimentalsys.EEXIST:
		return ErrnoEEXIST
	case experimentalsys.EACCES:
		return ErrnoEACCES
	case experimentalsys.EPERM:
		return ErrnoEPERM
	case experimentalsys.EISDIR:
		return ErrnoEISDIR
	case experimentalsys.ENOTDIR:
		return ErrnoENOTDIR
	case experimentalsys.ENOTSUP:
		return ErrnoEXDEV
	case experimentalsys.EINVAL:
		return ErrnoEINVAL
	case experimentalsys.EBADF:
		return ErrnoEBADF
	case experimentalsys.EROFS:
		return ErrnoEROFS
	default:
		return ErrnoEIO
	}
}

func statInfoToSys(st StatInfo) sys.Stat_t {
	mode := st.Mode
	if st.IsDir {
		mode |= fs.ModeDir
	}
	if st.IsSymlink {
		mode |= fs.ModeSymlink
	}
	mtim := st.ModTime.UnixNano()
	atim := mtim
	if !st.AccessTime.IsZero() {
		atim = st.AccessTime.UnixNano()
	}
	dev := st.Dev
	if dev == 0 {
		dev = 1
	}
	return sys.Stat_t{
		Dev:   dev,
		Ino:   st.Inode,
		Mode:  mode,
		Nlink: 1,
		Size:  st.Size,
		Atim:  atim,
		Mtim:  mtim,
		Ctim:  mtim,
	}
}

func cleanGuestRelPath(p string) string {
	cleaned := path.Clean("/" + strings.TrimPrefix(p, "/"))
	cleaned = strings.TrimPrefix(cleaned, "/")
	if cleaned == "" {
		return "."
	}
	return cleaned
}

// WorkspaceSysFSConfig configures a WorkspaceSysFS bridge mounted into wazero.
type WorkspaceSysFSConfig struct {
	Context     context.Context
	ExecutionID string
	Namespace   Namespace
	RootID      string
	Branch      string
	Adapter     WorkspaceAdapter
	Observer    OperationObserver
	Latch       *StopLatch
	Meter       *WorkMeter
	ViewGate    *ViewGate
	Accounting  *ExecutionAccounting
	Materialize func(ctx context.Context, relPath string) error
}

// WorkspaceSysFS implements wazero's experimental/sys.FS, routing every guest
// filesystem syscall through OperationObserver.Admit -> WorkspaceAdapter ->
// OperationObserver.RecordOutcome and wiring DecisionStop into StopLatch.
type WorkspaceSysFS struct {
	experimentalsys.UnimplementedFS

	ctx         context.Context
	executionID string
	namespace   Namespace
	rootID      string
	branch      string
	adapter     WorkspaceAdapter
	observer    OperationObserver
	latch       *StopLatch
	meter       *WorkMeter
	gate        *ViewGate
	accounting  *ExecutionAccounting
	prepare     func(ctx context.Context, relPath string) error
}

// OpenWriteDescriptors returns the count of host-tracked workspace write
// descriptors that remain unclosed.
func (w *WorkspaceSysFS) OpenWriteDescriptors() int64 {
	if w == nil || w.accounting == nil {
		return 0
	}
	return w.accounting.OpenWriteDescriptors()
}

// NewWorkspaceSysFS constructs a wazero sys.FS backed by WorkspaceAdapter and
// OperationObserver.
func NewWorkspaceSysFS(cfg WorkspaceSysFSConfig) *WorkspaceSysFS {
	ctx := cfg.Context
	if ctx == nil {
		ctx = context.Background()
	}
	ns := cfg.Namespace
	if ns == "" {
		ns = NamespaceWorkspace
	}
	acc := cfg.Accounting
	if acc == nil {
		acc = NewExecutionAccounting()
	}
	return &WorkspaceSysFS{
		ctx:         ctx,
		executionID: cfg.ExecutionID,
		namespace:   ns,
		rootID:      cfg.RootID,
		branch:      cfg.Branch,
		adapter:     cfg.Adapter,
		observer:    cfg.Observer,
		latch:       cfg.Latch,
		meter:       cfg.Meter,
		gate:        cfg.ViewGate,
		accounting:  acc,
		prepare:     cfg.Materialize,
	}
}

// materialize lets the mount's host put a file in place before the guest
// reads it. Only a file the host does not have reads as absent.
func (w *WorkspaceSysFS) materialize(opID, rel string) experimentalsys.Errno {
	if w.prepare == nil {
		return 0
	}
	err := w.prepare(w.ctx, rel)
	if err == nil {
		return 0
	}
	errno := ErrnoEIO
	switch {
	case errors.Is(err, fs.ErrNotExist):
		errno = ErrnoENOENT
	case errors.Is(err, fs.ErrPermission):
		errno = ErrnoEACCES
	}
	w.recordOutcome(opID, errno)
	return ErrnoToSys(errno)
}

type parentOpIDContextKey struct{}

// WithParentOperationID binds the originating reached-operation ID from the
// single admission owner (PY02's WorkspaceSysFS) onto ctx so child document
// reads, overlay events, and settlement publications link back to their
// originating syscall admission record.
func WithParentOperationID(ctx context.Context, opID string) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, parentOpIDContextKey{}, opID)
}

// ParentOperationID extracts the originating reached-operation ID from ctx,
// or returns the empty string if none is bound.
func ParentOperationID(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	v, _ := ctx.Value(parentOpIDContextKey{}).(string)
	return v
}

func (w *WorkspaceSysFS) admit(family EffectFamily, operation, relPath string, args map[string]any) (string, experimentalsys.Errno) {
	if w.latch != nil && w.latch.Stopped() {
		return "", experimentalsys.EACCES
	}
	seq := w.accounting.NextSeq()
	opID := fmt.Sprintf("%s-fs-%d", w.executionID, seq)
	// Enforce MaxHostWork BEFORE performing the host operation.
	if w.meter != nil && !w.meter.ReserveHostWork(1, opID) {
		return opID, experimentalsys.EACCES
	}
	if w.observer == nil {
		return opID, 0
	}

	op := ReachedOperation{
		OperationID: opID,
		ExecutionID: w.executionID,
		Family:      family,
		Operation:   operation,
		Target: CanonicalTarget{
			Namespace: w.namespace,
			RootID:    w.rootID,
			Branch:    w.branch,
			RelPath:   relPath,
		},
		Args:         args,
		HostWorkCost: 1,
	}
	dec, err := w.observer.Admit(w.ctx, op)
	if err != nil {
		if w.ctx.Err() != nil && w.latch != nil {
			w.latch.Trigger(TerminalStop{
				Code:        policycode.PythonCancelled,
				Reason:      err.Error(),
				OperationID: opID,
			})
		}
		return opID, experimentalsys.EIO
	}

	switch dec.Kind {
	case DecisionAllow:
		return opID, 0
	case DecisionDeny:
		if dec.Errno == ErrnoSuccess {
			return opID, experimentalsys.EACCES
		}
		return opID, ErrnoToSys(dec.Errno)
	case DecisionStop:
		stop := TerminalStop{
			Code:        policycode.CommandEffectNotAllowed,
			Reason:      dec.Reason,
			OperationID: opID,
		}
		if dec.Stop != nil {
			stop = *dec.Stop
			if stop.OperationID == "" {
				stop.OperationID = opID
			}
		}
		if w.latch != nil {
			w.latch.Trigger(stop)
		}
		return opID, experimentalsys.EACCES
	default:
		// Unknown decisions fail closed.
		return opID, experimentalsys.EACCES
	}
}

func (w *WorkspaceSysFS) recordOutcome(opID string, errno Errno) {
	if w.observer != nil && opID != "" {
		w.observer.RecordOutcome(w.ctx, opID, OperationOutcome{
			Succeeded:       errno == ErrnoSuccess,
			Errno:           errno,
			HostWorkCharged: 1,
		})
	}
}

// OpenFile implements experimental/sys.FS.
func (w *WorkspaceSysFS) OpenFile(p string, flag experimentalsys.Oflag, perm fs.FileMode) (experimentalsys.File, experimentalsys.Errno) {
	if w.adapter == nil {
		return nil, experimentalsys.ENOSYS
	}
	rel := cleanGuestRelPath(p)
	openFlags := OflagToOpenFlags(flag)
	isWrite := openFlags&(OpenWrite|OpenCreate|OpenTruncate|OpenAppend) != 0
	if w.gate != nil && !w.gate.Active() {
		if rel == "." && !isWrite {
			return &preopenPlaceholderDirFile{}, 0
		}
		return nil, experimentalsys.ENOENT
	}
	// On the reference wazero backend, no-follow path_filestat_set_times is
	// emulated via OpenFile + File.Utimens. Route that exact import to a
	// metadata-only handle that retains the final entry without granting data
	// read or write access.
	if st := wasiTimeStateFromContext(w.ctx); st != nil && st.inPathSetTimes && st.lookupFlags&wasiLookupSymlinkFollow == 0 {
		if !validateWASILookupFlags(st.lookupFlags) || !validateWASIFstFlags(st.fstFlags) {
			return nil, experimentalsys.EINVAL
		}
		return &noFollowMetaFile{fs: w, relPath: rel}, 0
	}
	family := EffectFilesystemRead
	if isWrite {
		family = EffectFilesystemWrite
	}

	opID, sysErr := w.admit(family, "open", rel, map[string]any{"flags": uint32(openFlags)})
	if sysErr != 0 {
		return nil, sysErr
	}
	if !isWrite {
		if vErr := w.materialize(opID, rel); vErr != 0 {
			return nil, vErr
		}
	}

	gf, errno := w.adapter.Open(WithParentOperationID(w.ctx, opID), OpenRequest{
		Path:  rel,
		Flags: openFlags,
		Mode:  perm,
	})
	w.recordOutcome(opID, errno)
	if errno != ErrnoSuccess {
		return nil, ErrnoToSys(errno)
	}
	if isWrite {
		w.accounting.AddOpenWrite(1)
	}
	return &workspaceSysFile{
		fs:         w,
		file:       gf,
		relPath:    rel,
		flags:      openFlags,
		isWrite:    isWrite,
		appendMode: openFlags&OpenAppend != 0,
	}, 0
}

// Stat implements experimental/sys.FS.
func (w *WorkspaceSysFS) Stat(p string) (sys.Stat_t, experimentalsys.Errno) {
	if w.adapter == nil {
		return sys.Stat_t{}, experimentalsys.ENOSYS
	}
	rel := cleanGuestRelPath(p)
	if w.gate != nil && !w.gate.Active() {
		if rel == "." {
			return sys.Stat_t{Dev: 1, Ino: 1, Mode: fs.ModeDir | 0o555, Nlink: 1}, 0
		}
		return sys.Stat_t{}, experimentalsys.ENOENT
	}
	opID, sysErr := w.admit(EffectFilesystemMetadata, "stat", rel, nil)
	if sysErr != 0 {
		return sys.Stat_t{}, sysErr
	}
	if vErr := w.materialize(opID, rel); vErr != 0 {
		return sys.Stat_t{}, vErr
	}
	st, errno := w.adapter.Stat(w.ctx, rel)
	w.recordOutcome(opID, errno)
	if errno != ErrnoSuccess {
		return sys.Stat_t{}, ErrnoToSys(errno)
	}
	return statInfoToSys(st), 0
}

// Lstat implements experimental/sys.FS.
func (w *WorkspaceSysFS) Lstat(p string) (sys.Stat_t, experimentalsys.Errno) {
	if w.adapter == nil {
		return sys.Stat_t{}, experimentalsys.ENOSYS
	}
	rel := cleanGuestRelPath(p)
	if w.gate != nil && !w.gate.Active() {
		if rel == "." {
			return sys.Stat_t{Dev: 1, Ino: 1, Mode: fs.ModeDir | 0o555, Nlink: 1}, 0
		}
		return sys.Stat_t{}, experimentalsys.ENOENT
	}
	opID, sysErr := w.admit(EffectFilesystemMetadata, "lstat", rel, nil)
	if sysErr != 0 {
		return sys.Stat_t{}, sysErr
	}
	if vErr := w.materialize(opID, rel); vErr != 0 {
		return sys.Stat_t{}, vErr
	}
	st, errno := w.adapter.Lstat(w.ctx, rel)
	w.recordOutcome(opID, errno)
	if errno != ErrnoSuccess {
		return sys.Stat_t{}, ErrnoToSys(errno)
	}
	return statInfoToSys(st), 0
}

// Mkdir implements experimental/sys.FS.
func (w *WorkspaceSysFS) Mkdir(p string, perm fs.FileMode) experimentalsys.Errno {
	if w.adapter == nil {
		return experimentalsys.ENOSYS
	}
	if w.gate != nil && !w.gate.Active() {
		return experimentalsys.ENOENT
	}
	rel := cleanGuestRelPath(p)
	opID, sysErr := w.admit(EffectFilesystemWrite, "mkdir", rel, nil)
	if sysErr != 0 {
		return sysErr
	}
	errno := w.adapter.Mkdir(WithParentOperationID(w.ctx, opID), rel, perm)
	w.recordOutcome(opID, errno)
	return ErrnoToSys(errno)
}

// Unlink implements experimental/sys.FS.
func (w *WorkspaceSysFS) Unlink(p string) experimentalsys.Errno {
	if w.adapter == nil {
		return experimentalsys.ENOSYS
	}
	if w.gate != nil && !w.gate.Active() {
		return experimentalsys.ENOENT
	}
	rel := cleanGuestRelPath(p)
	opID, sysErr := w.admit(EffectFilesystemWrite, "unlink", rel, nil)
	if sysErr != 0 {
		return sysErr
	}
	errno := w.adapter.Unlink(WithParentOperationID(w.ctx, opID), rel)
	w.recordOutcome(opID, errno)
	return ErrnoToSys(errno)
}

// Rmdir implements experimental/sys.FS.
func (w *WorkspaceSysFS) Rmdir(p string) experimentalsys.Errno {
	if w.adapter == nil {
		return experimentalsys.ENOSYS
	}
	if w.gate != nil && !w.gate.Active() {
		return experimentalsys.ENOENT
	}
	rel := cleanGuestRelPath(p)
	opID, sysErr := w.admit(EffectFilesystemWrite, "rmdir", rel, nil)
	if sysErr != 0 {
		return sysErr
	}
	errno := w.adapter.Rmdir(WithParentOperationID(w.ctx, opID), rel)
	w.recordOutcome(opID, errno)
	return ErrnoToSys(errno)
}

// RenameErrno performs an admitted rename and returns the exact pythonruntime.Errno
// (preserving ErrnoEXDEV across roots without lossy translation through wazero's
// experimental/sys.Errno subset).
func (w *WorkspaceSysFS) RenameErrno(from, to string) Errno {
	if w.adapter == nil {
		return ErrnoEIO
	}
	if w.gate != nil && !w.gate.Active() {
		return ErrnoENOENT
	}
	relFrom := cleanGuestRelPath(from)
	relTo := cleanGuestRelPath(to)
	opID, sysErr := w.admit(EffectFilesystemWrite, "rename", relFrom, map[string]any{"to": relTo})
	if sysErr != 0 {
		return SysToErrno(sysErr)
	}
	errno := w.adapter.Rename(WithParentOperationID(w.ctx, opID), relFrom, relTo)
	w.recordOutcome(opID, errno)
	return errno
}

// Rename implements experimental/sys.FS.
func (w *WorkspaceSysFS) Rename(from, to string) experimentalsys.Errno {
	if w.adapter == nil {
		return experimentalsys.ENOSYS
	}
	return ErrnoToSys(w.RenameErrno(from, to))
}

// Readlink implements experimental/sys.FS.
func (w *WorkspaceSysFS) Readlink(p string) (string, experimentalsys.Errno) {
	if w.adapter == nil {
		return "", experimentalsys.ENOSYS
	}
	if w.gate != nil && !w.gate.Active() {
		return "", experimentalsys.ENOENT
	}
	rel := cleanGuestRelPath(p)
	opID, sysErr := w.admit(EffectFilesystemMetadata, "readlink", rel, nil)
	if sysErr != 0 {
		return "", sysErr
	}
	target, errno := w.adapter.Readlink(w.ctx, rel)
	w.recordOutcome(opID, errno)
	return target, ErrnoToSys(errno)
}

// Utimens implements experimental/sys.FS (follow-symlinks path retiming).
func (w *WorkspaceSysFS) Utimens(p string, atim, mtim int64) experimentalsys.Errno {
	if st := wasiTimeStateFromContext(w.ctx); st != nil && st.inPathSetTimes {
		if !validateWASILookupFlags(st.lookupFlags) || !validateWASIFstFlags(st.fstFlags) {
			return experimentalsys.EINVAL
		}
	}
	return w.UtimensWithFollow(p, atim, mtim, true)
}

// UtimensWithFollow sets timestamps on p with explicit symlink follow control.
func (w *WorkspaceSysFS) UtimensWithFollow(p string, atim, mtim int64, follow bool) experimentalsys.Errno {
	if w.adapter == nil {
		return experimentalsys.ENOSYS
	}
	if w.gate != nil && !w.gate.Active() {
		return experimentalsys.ENOENT
	}
	tsAdapter, ok := w.adapter.(TimestampAdapter)
	if !ok {
		return experimentalsys.ENOSYS
	}
	rel := cleanGuestRelPath(p)
	opID, sysErr := w.admit(EffectFilesystemWrite, "utimens", rel, map[string]any{"follow_symlinks": follow})
	if sysErr != 0 {
		return sysErr
	}
	errno := tsAdapter.Utimens(WithParentOperationID(w.ctx, opID), rel, atim, mtim, follow)
	w.recordOutcome(opID, errno)
	return ErrnoToSys(errno)
}

type noFollowMetaFile struct {
	experimentalsys.UnimplementedFile
	fs      *WorkspaceSysFS
	relPath string
}

func (m *noFollowMetaFile) Utimens(atim, mtim int64) experimentalsys.Errno {
	return m.fs.UtimensWithFollow(m.relPath, atim, mtim, false)
}

func (m *noFollowMetaFile) Close() experimentalsys.Errno { return 0 }

type workspaceSysFile struct {
	experimentalsys.UnimplementedFile

	fs         *WorkspaceSysFS
	file       GuestFile
	relPath    string
	flags      OpenFlags
	isWrite    bool
	closed     atomic.Bool
	mu         sync.Mutex
	appendMode bool
	dirLoaded  bool
	dirEntries []experimentalsys.Dirent
	dirPos     int
}

func (f *workspaceSysFile) Dev() (uint64, experimentalsys.Errno) {
	st, errno := f.file.Stat()
	if errno != ErrnoSuccess {
		return 0, ErrnoToSys(errno)
	}
	if st.Dev == 0 {
		return 1, 0
	}
	return st.Dev, 0
}

func (f *workspaceSysFile) Ino() (sys.Inode, experimentalsys.Errno) {
	st, errno := f.file.Stat()
	if errno != ErrnoSuccess {
		return 0, ErrnoToSys(errno)
	}
	return st.Inode, 0
}

func (f *workspaceSysFile) IsDir() (bool, experimentalsys.Errno) {
	st, errno := f.file.Stat()
	if errno != ErrnoSuccess {
		return false, ErrnoToSys(errno)
	}
	return st.IsDir, 0
}

func (f *workspaceSysFile) IsAppend() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.appendMode
}

func (f *workspaceSysFile) SetAppend(enable bool) experimentalsys.Errno {
	f.mu.Lock()
	f.appendMode = enable
	f.mu.Unlock()
	return 0
}

func (f *workspaceSysFile) Stat() (sys.Stat_t, experimentalsys.Errno) {
	st, errno := f.file.Stat()
	if errno != ErrnoSuccess {
		return sys.Stat_t{}, ErrnoToSys(errno)
	}
	return statInfoToSys(st), 0
}

func (f *workspaceSysFile) Read(buf []byte) (int, experimentalsys.Errno) {
	if f.fs.latch != nil && f.fs.latch.Stopped() {
		return 0, experimentalsys.EACCES
	}
	if f.fs.meter != nil && len(buf) > 0 && !f.fs.meter.ReserveHostWork(1, "") {
		return 0, experimentalsys.EACCES
	}
	n, errno := f.file.Read(buf)
	return n, ErrnoToSys(errno)
}

func (f *workspaceSysFile) Pread(buf []byte, offset int64) (int, experimentalsys.Errno) {
	if offset < 0 {
		return 0, experimentalsys.EINVAL
	}
	if f.fs.latch != nil && f.fs.latch.Stopped() {
		return 0, experimentalsys.EACCES
	}
	if f.fs.meter != nil && len(buf) > 0 && !f.fs.meter.ReserveHostWork(1, "") {
		return 0, experimentalsys.EACCES
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	origPos, errno := f.file.SeekGuest(0, io.SeekCurrent)
	if errno != ErrnoSuccess {
		return 0, ErrnoToSys(errno)
	}
	if _, errno = f.file.SeekGuest(offset, io.SeekStart); errno != ErrnoSuccess {
		return 0, ErrnoToSys(errno)
	}
	n, readErr := f.file.Read(buf)
	_, _ = f.file.SeekGuest(origPos, io.SeekStart)
	return n, ErrnoToSys(readErr)
}

func (f *workspaceSysFile) reserveStagedBytes() func(int64) bool {
	if f.fs.meter == nil {
		return nil
	}
	return func(delta int64) bool {
		return f.fs.meter.ReserveStagedBytes(delta, "")
	}
}

func (f *workspaceSysFile) Write(buf []byte) (int, experimentalsys.Errno) {
	if f.fs.latch != nil && f.fs.latch.Stopped() {
		return 0, experimentalsys.EACCES
	}
	if f.fs.meter != nil && len(buf) > 0 && !f.fs.meter.ReserveHostWork(1, "") {
		return 0, experimentalsys.EACCES
	}
	if mf, ok := f.file.(MeteredGuestFile); ok {
		n, errno := mf.WriteMetered(buf, f.reserveStagedBytes())
		return n, ErrnoToSys(errno)
	}
	if f.fs.meter != nil && !f.fs.meter.ReserveStagedBytes(int64(len(buf)), "") {
		return 0, experimentalsys.EACCES
	}
	n, errno := f.file.Write(buf)
	return n, ErrnoToSys(errno)
}

func (f *workspaceSysFile) Pwrite(buf []byte, offset int64) (int, experimentalsys.Errno) {
	if offset < 0 {
		return 0, experimentalsys.EINVAL
	}
	if f.fs.latch != nil && f.fs.latch.Stopped() {
		return 0, experimentalsys.EACCES
	}
	if f.fs.meter != nil && len(buf) > 0 && !f.fs.meter.ReserveHostWork(1, "") {
		return 0, experimentalsys.EACCES
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	origPos, errno := f.file.SeekGuest(0, io.SeekCurrent)
	if errno != ErrnoSuccess {
		return 0, ErrnoToSys(errno)
	}
	if _, errno = f.file.SeekGuest(offset, io.SeekStart); errno != ErrnoSuccess {
		return 0, ErrnoToSys(errno)
	}
	var (
		n        int
		writeErr Errno
	)
	if mf, ok := f.file.(MeteredGuestFile); ok {
		n, writeErr = mf.WriteMetered(buf, f.reserveStagedBytes())
	} else {
		if f.fs.meter != nil && !f.fs.meter.ReserveStagedBytes(int64(len(buf)), "") {
			_, _ = f.file.SeekGuest(origPos, io.SeekStart)
			return 0, experimentalsys.EACCES
		}
		n, writeErr = f.file.Write(buf)
	}
	_, _ = f.file.SeekGuest(origPos, io.SeekStart)
	return n, ErrnoToSys(writeErr)
}

//nolint:govet // The Wazero filesystem interface returns a WASI errno.
func (f *workspaceSysFile) Seek(offset int64, whence int) (int64, experimentalsys.Errno) {
	if offset == 0 && whence == io.SeekStart {
		f.mu.Lock()
		f.dirLoaded = false
		f.dirEntries = nil
		f.dirPos = 0
		f.mu.Unlock()
	}
	pos, errno := f.file.SeekGuest(offset, whence)
	return pos, ErrnoToSys(errno)
}

func (f *workspaceSysFile) Truncate(size int64) experimentalsys.Errno {
	if f.fs.latch != nil && f.fs.latch.Stopped() {
		return experimentalsys.EACCES
	}
	if mf, ok := f.file.(MeteredGuestFile); ok {
		return ErrnoToSys(mf.TruncateMetered(size, f.reserveStagedBytes()))
	}
	return ErrnoToSys(f.file.Truncate(size))
}

func (f *workspaceSysFile) Sync() experimentalsys.Errno {
	return ErrnoToSys(f.file.Sync())
}

func (f *workspaceSysFile) Datasync() experimentalsys.Errno {
	return ErrnoToSys(f.file.Sync())
}

func (f *workspaceSysFile) Utimens(atim, mtim int64) experimentalsys.Errno {
	if f.fs.latch != nil && f.fs.latch.Stopped() {
		return experimentalsys.EACCES
	}
	if st := wasiTimeStateFromContext(f.fs.ctx); st != nil && st.inFdSetTimes {
		if !validateWASIFstFlags(st.fstFlags) {
			return experimentalsys.EINVAL
		}
	}
	tsFile, ok := f.file.(TimestampGuestFile)
	if !ok {
		return experimentalsys.ENOSYS
	}
	opID, sysErr := f.fs.admit(EffectFilesystemWrite, "utimens", f.relPath, map[string]any{"fd": true})
	if sysErr != 0 {
		return sysErr
	}
	errno := tsFile.Utimens(atim, mtim)
	f.fs.recordOutcome(opID, errno)
	return ErrnoToSys(errno)
}

func (f *workspaceSysFile) Readdir(n int) ([]experimentalsys.Dirent, experimentalsys.Errno) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.dirLoaded {
		opID, sysErr := f.fs.admit(EffectFilesystemMetadata, "readdir", f.relPath, nil)
		if sysErr != 0 {
			return nil, sysErr
		}
		entries, errno := f.fs.adapter.ReadDir(f.fs.ctx, f.relPath)
		f.fs.recordOutcome(opID, errno)
		if errno != ErrnoSuccess {
			return nil, ErrnoToSys(errno)
		}
		dirents := make([]experimentalsys.Dirent, 0, len(entries))
		for i, e := range entries {
			ft := e.Mode & fs.ModeType
			if e.IsDir {
				ft = fs.ModeDir
			} else if e.IsSymlink {
				ft = fs.ModeSymlink
			}
			dirents = append(dirents, experimentalsys.Dirent{
				Ino:  uint64(i + 1),
				Name: e.Name,
				Type: ft,
			})
		}
		f.dirEntries = dirents
		f.dirLoaded = true
		f.dirPos = 0
	}
	if f.dirPos >= len(f.dirEntries) {
		return nil, 0
	}
	end := len(f.dirEntries)
	if n > 0 && f.dirPos+n < end {
		end = f.dirPos + n
	}
	slice := f.dirEntries[f.dirPos:end]
	f.dirPos = end
	return slice, 0
}

func (f *workspaceSysFile) Close() experimentalsys.Errno {
	if f.closed.CompareAndSwap(false, true) && f.isWrite && f.fs != nil && f.fs.accounting != nil {
		f.fs.accounting.AddOpenWrite(-1)
	}
	return ErrnoToSys(f.file.Close())
}

// NullDeviceFS implements experimental/sys.FS for /dev, exposing /dev/null as
// an isolated guest null device without any host /dev access.
type NullDeviceFS struct {
	experimentalsys.UnimplementedFS
}

func (NullDeviceFS) OpenFile(p string, _ experimentalsys.Oflag, _ fs.FileMode) (experimentalsys.File, experimentalsys.Errno) {
	rel := cleanGuestRelPath(p)
	switch rel {
	case ".":
		return &nullDirFile{}, 0
	case "null":
		return &nullDeviceFile{}, 0
	default:
		return nil, experimentalsys.ENOENT
	}
}

func (NullDeviceFS) Stat(p string) (sys.Stat_t, experimentalsys.Errno) {
	rel := cleanGuestRelPath(p)
	switch rel {
	case ".":
		return sys.Stat_t{Dev: 2, Ino: 1, Mode: fs.ModeDir | 0o555, Nlink: 1}, 0
	case "null":
		return sys.Stat_t{Dev: 2, Ino: 2, Mode: fs.ModeDevice | fs.ModeCharDevice | 0o666, Nlink: 1}, 0
	default:
		return sys.Stat_t{}, experimentalsys.ENOENT
	}
}

func (n NullDeviceFS) Lstat(p string) (sys.Stat_t, experimentalsys.Errno) {
	return n.Stat(p)
}

func (NullDeviceFS) Mkdir(string, fs.FileMode) experimentalsys.Errno { return experimentalsys.EROFS }
func (NullDeviceFS) Unlink(string) experimentalsys.Errno             { return experimentalsys.EROFS }
func (NullDeviceFS) Rmdir(string) experimentalsys.Errno              { return experimentalsys.EROFS }
func (NullDeviceFS) Rename(string, string) experimentalsys.Errno     { return experimentalsys.EROFS }

type nullDirFile struct {
	experimentalsys.UnimplementedFile
	read bool
}

func (d *nullDirFile) Dev() (uint64, experimentalsys.Errno)    { return 2, 0 }
func (d *nullDirFile) Ino() (sys.Inode, experimentalsys.Errno) { return 1, 0 }
func (d *nullDirFile) IsDir() (bool, experimentalsys.Errno)    { return true, 0 }
func (d *nullDirFile) Stat() (sys.Stat_t, experimentalsys.Errno) {
	return sys.Stat_t{Dev: 2, Ino: 1, Mode: fs.ModeDir | 0o555, Nlink: 1}, 0
}
func (d *nullDirFile) Readdir(_ int) ([]experimentalsys.Dirent, experimentalsys.Errno) {
	if d.read {
		return nil, 0
	}
	d.read = true
	return []experimentalsys.Dirent{{Ino: 2, Name: "null", Type: fs.ModeDevice | fs.ModeCharDevice}}, 0
}

//nolint:govet // The Wazero filesystem interface returns a WASI errno.
func (d *nullDirFile) Seek(offset int64, whence int) (int64, experimentalsys.Errno) {
	if offset == 0 && whence == io.SeekStart {
		d.read = false
		return 0, 0
	}
	return 0, experimentalsys.EINVAL
}
func (d *nullDirFile) Close() experimentalsys.Errno { return 0 }

type nullDeviceFile struct {
	experimentalsys.UnimplementedFile
}

func (nullDeviceFile) Dev() (uint64, experimentalsys.Errno)     { return 2, 0 }
func (nullDeviceFile) Ino() (sys.Inode, experimentalsys.Errno)  { return 2, 0 }
func (nullDeviceFile) IsDir() (bool, experimentalsys.Errno)     { return false, 0 }
func (nullDeviceFile) IsAppend() bool                           { return false }
func (nullDeviceFile) SetAppend(bool) experimentalsys.Errno     { return 0 }
func (nullDeviceFile) Read([]byte) (int, experimentalsys.Errno) { return 0, 0 }
func (nullDeviceFile) Write(p []byte) (int, experimentalsys.Errno) {
	return len(p), 0
}

//nolint:govet // The Wazero filesystem interface returns a WASI errno.
func (nullDeviceFile) Seek(int64, int) (int64, experimentalsys.Errno) { return 0, 0 }
func (nullDeviceFile) Truncate(int64) experimentalsys.Errno           { return 0 }
func (nullDeviceFile) Sync() experimentalsys.Errno                    { return 0 }
func (nullDeviceFile) Datasync() experimentalsys.Errno                { return 0 }
func (nullDeviceFile) Stat() (sys.Stat_t, experimentalsys.Errno) {
	return sys.Stat_t{Dev: 2, Ino: 2, Mode: fs.ModeDevice | fs.ModeCharDevice | 0o666, Nlink: 1}, 0
}
func (nullDeviceFile) Close() experimentalsys.Errno { return 0 }
