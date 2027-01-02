package pythonruntime

import (
	"io"
	"io/fs"
	"path"
	"strings"
	"sync"
	"sync/atomic"

	experimentalsys "github.com/tetratelabs/wazero/experimental/sys"
	"github.com/tetratelabs/wazero/sys"
)

const (
	// GuestControlBridgeMount is the reserved guest mount hosting the one-way
	// view activation control entry and the host-mediated HTTP request bridge.
	GuestControlBridgeMount = "/.pw_http"
	// GuestActivateFile is the control filename inside GuestControlBridgeMount
	// whose first read-only open transitions the execution from trusted
	// bootstrap into the captured document view.
	GuestActivateFile = "activate"
	// GuestActivatePath is the full guest path opened by the trusted bootstrap
	// to activate the document view.
	GuestActivatePath = GuestControlBridgeMount + "/" + GuestActivateFile
	// guestLookedDir is the control folder below which the bootstrap looks up a
	// path that the submitted code itself just looked for and did not find.
	guestLookedDir = "looked"
)

// ViewGate coordinates the one-way transition from trusted interpreter startup
// to the caller's captured document view. Both execution engines share a single
// ViewGate across the control bridge and every mounted document adapter.
type ViewGate struct {
	active atomic.Bool

	mu          sync.Mutex
	subscribers []func()
}

// NewViewGate constructs an unactivated ViewGate.
func NewViewGate() *ViewGate {
	return &ViewGate{}
}

// Active reports whether the one-way view activation has occurred.
func (g *ViewGate) Active() bool {
	if g == nil {
		return true
	}
	return g.active.Load()
}

// OnActivate registers fn to run when Activate transitions the gate from
// inactive to active. If the gate is already active, fn runs immediately.
func (g *ViewGate) OnActivate(fn func()) {
	if g == nil || fn == nil {
		return
	}
	g.mu.Lock()
	if g.active.Load() {
		g.mu.Unlock()
		fn()
		return
	}
	g.subscribers = append(g.subscribers, fn)
	g.mu.Unlock()
}

// Activate atomically transitions the gate from inactive to active. It returns
// true only for the first call; subsequent calls return false without
// resetting state or re-running subscribers.
func (g *ViewGate) Activate() bool {
	if g == nil {
		return false
	}
	g.mu.Lock()
	if !g.active.CompareAndSwap(false, true) {
		g.mu.Unlock()
		return false
	}
	subs := g.subscribers
	g.subscribers = nil
	g.mu.Unlock()
	for _, fn := range subs {
		fn()
	}
	return true
}

// ExecutionAccounting shares operation-ID allocation and open write-descriptor
// tracking across every document mount in a single execution.
type ExecutionAccounting struct {
	opSeq          atomic.Uint64
	openWriteDescs atomic.Int64
}

// NewExecutionAccounting constructs a fresh per-execution accounting state.
func NewExecutionAccounting() *ExecutionAccounting {
	return &ExecutionAccounting{}
}

// NextSeq returns the next monotonically increasing operation sequence number.
func (a *ExecutionAccounting) NextSeq() uint64 {
	return a.opSeq.Add(1)
}

// AddOpenWrite adjusts the count of currently open workspace write descriptors.
func (a *ExecutionAccounting) AddOpenWrite(delta int64) {
	a.openWriteDescs.Add(delta)
}

// OpenWriteDescriptors returns the count of unclosed workspace write
// descriptors across all mounts in the execution.
func (a *ExecutionAccounting) OpenWriteDescriptors() int64 {
	if a == nil {
		return 0
	}
	return a.openWriteDescs.Load()
}

// controlBridgeFS serves /.pw_http/activate as a one-way read-only activation
// trigger and delegates all other entries (such as /.pw_http/request) to an
// optional underlying HTTP bridge filesystem.
type controlBridgeFS struct {
	experimentalsys.UnimplementedFS

	gate       *ViewGate
	httpBridge experimentalsys.FS
	latch      *StopLatch
	outside    *OutsidePathRecorder
}

func newControlBridgeFS(gate *ViewGate, outside *OutsidePathRecorder, httpBridge experimentalsys.FS, latch *StopLatch) *controlBridgeFS {
	return &controlBridgeFS{
		gate:       gate,
		outside:    outside,
		httpBridge: httpBridge,
		latch:      latch,
	}
}

func parseControlRelPath(p string) (string, experimentalsys.Errno) {
	if strings.ContainsRune(p, 0) {
		return "", experimentalsys.EINVAL
	}
	if strings.HasPrefix(p, "/") {
		return "", experimentalsys.EPERM
	}
	if p == "" || p == "." {
		return ".", 0
	}
	for _, seg := range strings.Split(p, "/") {
		if seg == ".." {
			return "", experimentalsys.EPERM
		}
	}
	cleaned := path.Clean(p)
	if cleaned == ".." || strings.HasPrefix(cleaned, "../") {
		return "", experimentalsys.EPERM
	}
	return cleaned, 0
}

func (c *controlBridgeFS) OpenFile(p string, flags experimentalsys.Oflag, mode fs.FileMode) (experimentalsys.File, experimentalsys.Errno) {
	if c.latch != nil && c.latch.Stopped() {
		return nil, experimentalsys.EACCES
	}
	rel, perr := parseControlRelPath(p)
	if perr != 0 {
		return nil, perr
	}
	switch rel {
	case ".":
		isWrite := flags&(experimentalsys.O_WRONLY|experimentalsys.O_RDWR|experimentalsys.O_CREAT|experimentalsys.O_TRUNC|experimentalsys.O_APPEND) != 0
		if isWrite {
			return nil, experimentalsys.EACCES
		}
		return &controlBridgeDirFile{}, 0
	case GuestActivateFile:
		if flags&experimentalsys.O_DIRECTORY != 0 || strings.HasSuffix(p, "/") {
			return nil, experimentalsys.ENOTDIR
		}
		isWrite := flags&(experimentalsys.O_WRONLY|experimentalsys.O_RDWR|experimentalsys.O_CREAT|experimentalsys.O_TRUNC|experimentalsys.O_APPEND) != 0
		if isWrite {
			return nil, experimentalsys.EACCES
		}
		if c.gate == nil || !c.gate.Activate() {
			return nil, experimentalsys.EACCES
		}
		return &activateEOFFile{}, 0
	default:
		if c.httpBridge != nil {
			return c.httpBridge.OpenFile(p, flags, mode)
		}
		return nil, experimentalsys.ENOENT
	}
}

func (c *controlBridgeFS) Stat(p string) (sys.Stat_t, experimentalsys.Errno) {
	rel, perr := parseControlRelPath(p)
	if perr != 0 {
		return sys.Stat_t{}, perr
	}
	switch rel {
	case ".":
		return sys.Stat_t{Dev: 4, Ino: 1, Mode: fs.ModeDir | 0o700, Nlink: 1}, 0
	case GuestActivateFile:
		if strings.HasSuffix(p, "/") {
			return sys.Stat_t{}, experimentalsys.ENOTDIR
		}
		return sys.Stat_t{Dev: 4, Ino: 3, Mode: 0o400, Nlink: 1}, 0
	default:
		if looked, ok := strings.CutPrefix(rel, guestLookedDir); ok && (looked == "" || looked[0] == '/') {
			c.outside.looked(looked)
			return sys.Stat_t{}, experimentalsys.ENOENT
		}
		if c.httpBridge != nil {
			return c.httpBridge.Stat(p)
		}
		return sys.Stat_t{}, experimentalsys.ENOENT
	}
}

func (c *controlBridgeFS) Lstat(p string) (sys.Stat_t, experimentalsys.Errno) {
	return c.Stat(p)
}

func (c *controlBridgeFS) Mkdir(string, fs.FileMode) experimentalsys.Errno {
	return experimentalsys.EROFS
}
func (c *controlBridgeFS) Unlink(string) experimentalsys.Errno         { return experimentalsys.EROFS }
func (c *controlBridgeFS) Rmdir(string) experimentalsys.Errno          { return experimentalsys.EROFS }
func (c *controlBridgeFS) Rename(string, string) experimentalsys.Errno { return experimentalsys.EROFS }

type controlBridgeDirFile struct {
	experimentalsys.UnimplementedFile
}

func (controlBridgeDirFile) Dev() (uint64, experimentalsys.Errno)    { return 4, 0 }
func (controlBridgeDirFile) Ino() (sys.Inode, experimentalsys.Errno) { return 1, 0 }
func (controlBridgeDirFile) IsDir() (bool, experimentalsys.Errno)    { return true, 0 }
func (controlBridgeDirFile) Stat() (sys.Stat_t, experimentalsys.Errno) {
	return sys.Stat_t{Dev: 4, Ino: 1, Mode: fs.ModeDir | 0o700, Nlink: 1}, 0
}
func (controlBridgeDirFile) Readdir(int) ([]experimentalsys.Dirent, experimentalsys.Errno) {
	return nil, 0
}
func (controlBridgeDirFile) Close() experimentalsys.Errno { return 0 }

type activateEOFFile struct {
	experimentalsys.UnimplementedFile
}

func (activateEOFFile) Dev() (uint64, experimentalsys.Errno)     { return 4, 0 }
func (activateEOFFile) Ino() (sys.Inode, experimentalsys.Errno)  { return 3, 0 }
func (activateEOFFile) IsDir() (bool, experimentalsys.Errno)     { return false, 0 }
func (activateEOFFile) Read([]byte) (int, experimentalsys.Errno) { return 0, 0 }
func (activateEOFFile) Write([]byte) (int, experimentalsys.Errno) {
	return 0, experimentalsys.EACCES
}

//nolint:govet // The Wazero filesystem interface returns a WASI errno.
func (activateEOFFile) Seek(offset int64, whence int) (int64, experimentalsys.Errno) {
	if offset == 0 && (whence == io.SeekStart || whence == io.SeekCurrent || whence == io.SeekEnd) {
		return 0, 0
	}
	return 0, experimentalsys.EINVAL
}
func (activateEOFFile) Stat() (sys.Stat_t, experimentalsys.Errno) {
	return sys.Stat_t{Dev: 4, Ino: 3, Mode: 0o400, Nlink: 1}, 0
}
func (activateEOFFile) Close() experimentalsys.Errno { return 0 }

// preopenPlaceholderDirFile supplies minimal preopen directory metadata during
// WASI startup before ViewGate activation without enumerating or touching any
// project document adapter or observer.
type preopenPlaceholderDirFile struct {
	experimentalsys.UnimplementedFile
}

func (preopenPlaceholderDirFile) Dev() (uint64, experimentalsys.Errno)    { return 1, 0 }
func (preopenPlaceholderDirFile) Ino() (sys.Inode, experimentalsys.Errno) { return 1, 0 }
func (preopenPlaceholderDirFile) IsDir() (bool, experimentalsys.Errno)    { return true, 0 }
func (preopenPlaceholderDirFile) Stat() (sys.Stat_t, experimentalsys.Errno) {
	return sys.Stat_t{Dev: 1, Ino: 1, Mode: fs.ModeDir | 0o555, Nlink: 1}, 0
}
func (preopenPlaceholderDirFile) Readdir(int) ([]experimentalsys.Dirent, experimentalsys.Errno) {
	return nil, experimentalsys.EACCES
}
func (preopenPlaceholderDirFile) Close() experimentalsys.Errno { return 0 }
