//go:build darwin

package sandboxmark

/*
#include <bsm/audit.h>
#include <errno.h>
#include <libproc.h>
#include <limits.h>
#include <stddef.h>
#include <stdlib.h>
#include <string.h>
#include <sys/proc_info.h>
#include <sys/socket.h>
#include <sys/types.h>
#include <sys/un.h>

extern int sandbox_check(pid_t pid, const char *operation, int type, ...);
extern int sandbox_check_by_audit_token(audit_token_t au, const char *operation, int type, ...);
extern const int SANDBOX_CHECK_NO_REPORT;

_Static_assert(sizeof(audit_token_t) == 8 * sizeof(uint32_t), "audit_token_t size");

// SANDBOX_FILTER_PATH is 1 in the sandbox filter enumeration.
static int mark_write_allowed(pid_t pid, const char *path) {
    return sandbox_check(pid, "file-write-data", 1 | SANDBOX_CHECK_NO_REPORT, path) == 0;
}
static int mark_pid_sandboxed(pid_t pid) {
    return sandbox_check(pid, 0, 0) == 1;
}
static int mark_token_sandboxed(const uint32_t raw[8]) {
    audit_token_t au;
    memcpy(&au, raw, sizeof(au));
    return sandbox_check_by_audit_token(au, NULL, 0) == 1;
}
static int mark_token_write_allowed(const uint32_t raw[8], const char *path) {
    audit_token_t au;
    memcpy(&au, raw, sizeof(au));
    return sandbox_check_by_audit_token(au, "file-write-data", 1 | SANDBOX_CHECK_NO_REPORT, path) == 0;
}

struct pw_unix_socket_path {
    char path[sizeof(((struct sockaddr_un *)0)->sun_path) + 1];
};

static int pw_unix_listening_sockets(int pid, struct pw_unix_socket_path **out_paths, int *out_count) {
    *out_paths = NULL;
    *out_count = 0;
    errno = 0;
    int size = proc_pidinfo(pid, PROC_PIDLISTFDS, 0, NULL, 0);
    if (size < 0) return errno ? errno : ESRCH;
    if (size == 0) return 0;
    if (size > INT_MAX - 64 * (int)sizeof(struct proc_fdinfo)) return EOVERFLOW;
    size += 64 * (int)sizeof(struct proc_fdinfo);
    struct proc_fdinfo *fds = malloc((size_t)size);
    if (fds == NULL) return ENOMEM;
    int n = proc_pidinfo(pid, PROC_PIDLISTFDS, 0, fds, size);
    if (n < 0 || n >= size) {
        int err = errno ? errno : EAGAIN;
        free(fds);
        return err;
    }
    int fdcount = n / (int)sizeof(struct proc_fdinfo);
    if (fdcount == 0) {
        free(fds);
        return 0;
    }
    struct pw_unix_socket_path *out = calloc((size_t)fdcount, sizeof(struct pw_unix_socket_path));
    if (out == NULL) {
        free(fds);
        return ENOMEM;
    }
    for (int i = 0; i < fdcount; i++) {
        if (fds[i].proc_fdtype != PROX_FDTYPE_SOCKET) continue;
        struct socket_fdinfo info;
        errno = 0;
        int got = proc_pidfdinfo(pid, fds[i].proc_fd, PROC_PIDFDSOCKETINFO, &info, sizeof(info));
        if (got < (int)(offsetof(struct socket_fdinfo, psi.soi_proto.pri_un) + sizeof(struct un_sockinfo))) {
            continue;
        }
        if (info.psi.soi_family != AF_UNIX || info.psi.soi_kind != SOCKINFO_UN) {
            continue;
        }
        int listening = 0;
        if (info.psi.soi_type == SOCK_DGRAM) {
            listening = info.psi.soi_proto.pri_un.unsi_caddr.ua_sun.sun_path[0] == '\0';
        } else {
            listening = (info.psi.soi_options & SO_ACCEPTCONN) != 0;
        }
        if (!listening) {
            continue;
        }
        const char *raw_path = info.psi.soi_proto.pri_un.unsi_addr.ua_sun.sun_path;
        size_t max_len = sizeof(info.psi.soi_proto.pri_un.unsi_addr.ua_sun.sun_path);
        size_t len = strnlen(raw_path, max_len);
        if (len == 0) {
            continue;
        }
        memcpy(out[*out_count].path, raw_path, len);
        out[*out_count].path[len] = '\0';
        (*out_count)++;
    }
    free(fds);
    if (*out_count == 0) {
        free(out);
        return 0;
    }
    *out_paths = out;
    return 0;
}
*/
import "C"

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"sync"
	"syscall"
	"time"
	"unsafe"

	"github.com/lycaon/lycaon/internal/configdir"
	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/osprocess"
	"golang.org/x/sys/unix"
)

var current struct {
	mu  sync.Mutex
	dir string
}

var liveLaunchMarks = struct {
	mu      sync.RWMutex
	byDir   map[string]Owner
	byOwner map[Owner]map[string]struct{}
}{
	byDir:   make(map[string]Owner),
	byOwner: make(map[Owner]map[string]struct{}),
}

// RegisterLaunch associates a live launch mark with its owning project and chat.
func RegisterLaunch(owner Owner, mark Launch) {
	if mark.dir == "" || owner.ProjectID == "" || owner.ChatID == "" {
		return
	}
	liveLaunchMarks.mu.Lock()
	defer liveLaunchMarks.mu.Unlock()
	if prev, ok := liveLaunchMarks.byDir[mark.dir]; ok && prev != owner {
		delete(liveLaunchMarks.byOwner[prev], mark.dir)
		if len(liveLaunchMarks.byOwner[prev]) == 0 {
			delete(liveLaunchMarks.byOwner, prev)
		}
	}
	liveLaunchMarks.byDir[mark.dir] = owner
	dirs := liveLaunchMarks.byOwner[owner]
	if dirs == nil {
		dirs = make(map[string]struct{})
		liveLaunchMarks.byOwner[owner] = dirs
	}
	dirs[mark.dir] = struct{}{}
}

// UnregisterLaunch removes a launch mark from the live chat index without
// deleting its marker files.
func UnregisterLaunch(mark Launch) {
	unregisterMarkDir(mark.dir)
}

// LiveMarks returns the active launch mark directories owned by owner.
func LiveMarks(owner Owner) []string {
	if owner.ProjectID == "" || owner.ChatID == "" {
		return nil
	}
	liveLaunchMarks.mu.RLock()
	dirs := liveLaunchMarks.byOwner[owner]
	if len(dirs) == 0 {
		liveLaunchMarks.mu.RUnlock()
		return nil
	}
	out := make([]string, 0, len(dirs))
	for dir := range dirs {
		out = append(out, dir)
	}
	liveLaunchMarks.mu.RUnlock()
	sort.Strings(out)
	return out
}

func unregisterMarkDir(dir string) {
	if dir == "" {
		return
	}
	liveLaunchMarks.mu.Lock()
	defer liveLaunchMarks.mu.Unlock()
	owner, ok := liveLaunchMarks.byDir[dir]
	if !ok {
		return
	}
	delete(liveLaunchMarks.byDir, dir)
	delete(liveLaunchMarks.byOwner[owner], dir)
	if len(liveLaunchMarks.byOwner[owner]) == 0 {
		delete(liveLaunchMarks.byOwner, owner)
	}
}

// OwnPath is the marker every profile admits, or empty while no mark is enabled.
func OwnPath() string {
	current.mu.Lock()
	defer current.mu.Unlock()
	if current.dir == "" {
		return ""
	}
	return filepath.Join(current.dir, ownName)
}

// Enable creates a fresh mark that every later profile carries and returns its
// directory, which the caller hands to whatever kills processes still running
// under it and then removes it.
func Enable() (string, error) {
	dir, err := create()
	if err != nil {
		return "", fmt.Errorf("sandbox ownership mark: %w", err)
	}
	current.mu.Lock()
	current.dir = dir
	current.mu.Unlock()
	return dir, nil
}

// NewLaunch creates a mark without modifying the active engine-wide mark.
func NewLaunch() (Launch, error) {
	dir, err := create()
	if err != nil {
		return Launch{}, fmt.Errorf("sandbox launch mark: %w", err)
	}
	return Launch{dir: dir}, nil
}

// Settle kills only live processes with this launch's mark after its leader exits
// and returns the count of distinct processes ended.
func (m Launch) Settle() (int, error) {
	if m.dir == "" {
		return 0, nil
	}
	seen := make(map[osprocess.Incarnation]struct{})
	deadline := time.Now().Add(2 * time.Second)
	for {
		procs, err := markedProcesses(m.dir)
		if err != nil || len(procs) == 0 {
			return len(seen), err
		}
		var signalErr error
		for _, inc := range procs {
			if err := osprocess.Signal(inc, syscall.SIGKILL); err != nil {
				if !errors.Is(err, syscall.ESRCH) {
					signalErr = errors.Join(signalErr, err)
				}
				continue
			}
			seen[inc] = struct{}{}
		}
		if signalErr != nil {
			return len(seen), fmt.Errorf("stop marked sandbox processes: %w", signalErr)
		}
		// Rescan for a child forked before the preceding signal took effect.
		if time.Now().After(deadline) {
			return len(seen), errors.New("marked sandbox processes did not settle")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func create() (string, error) {
	root, err := configdir.Root()
	if err != nil {
		return "", err
	}
	parent := filepath.Join(root, DirectoryName)
	if err := os.MkdirAll(parent, 0o700); err != nil {
		return "", err
	}
	nonce := make([]byte, 8)
	if _, err := rand.Read(nonce); err != nil {
		return "", err
	}
	dir := filepath.Join(parent, strconv.Itoa(os.Getpid())+"-"+hex.EncodeToString(nonce))
	if err := os.Mkdir(dir, 0o700); err != nil {
		return "", err
	}
	complete := false
	defer func() {
		if !complete {
			removeMarker(dir)
		}
	}()
	for _, name := range []string{ownName, foreignName} {
		// Read-only, so the rule admits no actual write.
		file, err := fseffect.OpenWrite(fseffect.Location{Root: dir, Rel: name}, false, 0o400)
		if err != nil {
			return "", err
		}
		_ = file.Close()
	}
	// Sandbox literals match the resolved path.
	resolved, err := filepath.EvalSymlinks(dir)
	complete = err == nil
	return resolved, err
}

// Processes lists the live processes running under a profile that holds the
// markers in dir. Each incarnation is taken before its check, so a pid reused
// after the check never matches it.
func Processes(dir string) []osprocess.Incarnation {
	procs, _ := markedProcesses(dir)
	return procs
}

func markedProcesses(dir string) ([]osprocess.Incarnation, error) {
	own := C.CString(filepath.Join(dir, ownName))
	defer C.free(unsafe.Pointer(own))
	foreign := C.CString(filepath.Join(dir, foreignName))
	defer C.free(unsafe.Pointer(foreign))
	procs, err := unix.SysctlKinfoProcSlice("kern.proc.all")
	if err != nil {
		return nil, fmt.Errorf("list processes under sandbox mark: %w", err)
	}
	self := os.Getpid()
	const zombie = 5 // XNU's SZOMB
	var out []osprocess.Incarnation
	for i := range procs {
		pid := int(procs[i].Proc.P_pid)
		if pid <= 1 || pid == self || procs[i].Proc.P_stat == zombie {
			continue
		}
		inc, ok := osprocess.IncarnationOf(pid)
		if !ok {
			continue
		}
		cpid := C.pid_t(pid)
		if C.mark_pid_sandboxed(cpid) == 1 && C.mark_write_allowed(cpid, own) == 1 && C.mark_write_allowed(cpid, foreign) == 0 {
			out = append(out, inc)
		}
	}
	return out, nil
}

// AuditTokenMatchesOwner reports whether the process identified by token carries
// a live launch mark belonging to owner.
func AuditTokenMatchesOwner(token [8]uint32, owner Owner) bool {
	dirs := LiveMarks(owner)
	if len(dirs) == 0 {
		return false
	}
	var raw [8]C.uint32_t
	for i := range token {
		raw[i] = C.uint32_t(token[i])
	}
	if C.mark_token_sandboxed(&raw[0]) != 1 {
		return false
	}
	for _, dir := range dirs {
		own := C.CString(filepath.Join(dir, ownName))
		foreign := C.CString(filepath.Join(dir, foreignName))
		matched := C.mark_token_write_allowed(&raw[0], own) == 1 && C.mark_token_write_allowed(&raw[0], foreign) == 0
		C.free(unsafe.Pointer(own))
		C.free(unsafe.Pointer(foreign))
		if matched {
			return true
		}
	}
	return false
}

// ListeningUnixSockets returns the deduplicated, sorted absolute paths of Unix
// sockets that live processes under owner's active launch marks are listening on.
func ListeningUnixSockets(owner Owner) []string {
	dirs := LiveMarks(owner)
	if len(dirs) == 0 {
		return nil
	}
	procs, err := processesUnderMarks(dirs)
	if err != nil || len(procs) == 0 {
		return nil
	}
	seen := make(map[string]struct{})
	var out []string
	for _, inc := range procs {
		paths := listeningUnixSocketsOfPID(inc)
		for _, p := range paths {
			if !filepath.IsAbs(p) {
				continue
			}
			if _, ok := seen[p]; ok {
				continue
			}
			seen[p] = struct{}{}
			out = append(out, p)
		}
	}
	sort.Strings(out)
	return out
}

func processesUnderMarks(dirs []string) ([]osprocess.Incarnation, error) {
	type markPair struct {
		own, foreign *C.char
	}
	pairs := make([]markPair, len(dirs))
	for i, dir := range dirs {
		pairs[i] = markPair{
			own:     C.CString(filepath.Join(dir, ownName)),
			foreign: C.CString(filepath.Join(dir, foreignName)),
		}
	}
	defer func() {
		for _, pair := range pairs {
			C.free(unsafe.Pointer(pair.own))
			C.free(unsafe.Pointer(pair.foreign))
		}
	}()
	procs, err := unix.SysctlKinfoProcSlice("kern.proc.all")
	if err != nil {
		return nil, fmt.Errorf("list processes under sandbox marks: %w", err)
	}
	self := os.Getpid()
	const zombie = 5 // XNU's SZOMB
	var out []osprocess.Incarnation
	for i := range procs {
		pid := int(procs[i].Proc.P_pid)
		if pid <= 1 || pid == self || procs[i].Proc.P_stat == zombie {
			continue
		}
		inc, ok := osprocess.IncarnationOf(pid)
		if !ok {
			continue
		}
		cpid := C.pid_t(pid)
		if C.mark_pid_sandboxed(cpid) != 1 {
			continue
		}
		for _, pair := range pairs {
			if C.mark_write_allowed(cpid, pair.own) == 1 && C.mark_write_allowed(cpid, pair.foreign) == 0 {
				out = append(out, inc)
				break
			}
		}
	}
	return out, nil
}

func listeningUnixSocketsOfPID(inc osprocess.Incarnation) []string {
	var raw *C.struct_pw_unix_socket_path
	var count C.int
	if C.pw_unix_listening_sockets(C.int(inc.PID), &raw, &count) != 0 || raw == nil || count <= 0 {
		return nil
	}
	defer C.free(unsafe.Pointer(raw))
	if !inc.Alive() {
		return nil
	}
	entries := unsafe.Slice(raw, int(count))
	out := make([]string, 0, len(entries))
	for i := range entries {
		if path := C.GoString(&entries[i].path[0]); path != "" {
			out = append(out, path)
		}
	}
	return out
}
