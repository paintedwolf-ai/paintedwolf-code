//go:build linux

package fuselinux

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/lycaon/lycaon/internal/layeredfs/adapter"
	"golang.org/x/sys/unix"
)

const deadMountProbeBound = 5 * time.Second

const (
	fuseConnectionsRoot = "/sys/fs/fuse/connections"
	sigkillPendingBit   = 1 << (uint(unix.SIGKILL) - 1)
)

type kernelMountEntry struct {
	mountID       string
	devMajorMinor string
	mountPoint    string
	mountOptions  string
	filesystem    string
	source        string
	superOptions  string
}

func statDeviceID(path string) (uint64, error) {
	var st unix.Stat_t
	if err := unix.Stat(path, &st); err != nil {
		return 0, err
	}
	return uint64(st.Dev), nil
}

func checkFUSEDeviceAvailable(path string) error {
	fd, err := unix.Open(path, unix.O_RDWR|unix.O_CLOEXEC, 0)
	if err != nil {
		return fmt.Errorf("open %s: %w", path, err)
	}
	_ = unix.Close(fd)
	return nil
}

func closeRawFD(fd int) {
	if fd >= 0 {
		_ = unix.Close(fd)
	}
}

func verifyKernelMountInfo(mountPath, expectedFSName string, uid, gid uint32) (kernelMountEntry, error) {
	canonicalMount := canonicalPath(mountPath)
	entries, err := readMountInfoEntries()
	if err != nil {
		return kernelMountEntry{}, err
	}
	var matched *kernelMountEntry
	for i := range entries {
		entry := &entries[i]
		if strings.HasPrefix(entry.filesystem, "fuse") && entry.mountPoint == canonicalMount {
			matched = entry
		}
	}
	if matched == nil {
		return kernelMountEntry{}, fmt.Errorf("fuselinux: kernel mount table has no active FUSE entry for %s", canonicalMount)
	}
	wantFSType := "fuse." + DefaultSubtype
	if matched.filesystem != wantFSType {
		return kernelMountEntry{}, fmt.Errorf("fuselinux: unexpected kernel fstype %q (want %s)", matched.filesystem, wantFSType)
	}
	if expectedFSName != "" && matched.source != "" && matched.source != expectedFSName {
		return kernelMountEntry{}, fmt.Errorf("fuselinux: unexpected mount source %q (want %q)", matched.source, expectedFSName)
	}
	for _, want := range []string{"nosuid", "nodev"} {
		if !hasMountOption(matched.mountOptions, want) {
			return kernelMountEntry{}, fmt.Errorf("fuselinux: mount options %q missing %s", matched.mountOptions, want)
		}
	}
	wantUID := fmt.Sprintf("user_id=%d", uid)
	wantGID := fmt.Sprintf("group_id=%d", gid)
	hasUID := false
	hasGID := false
	for _, opt := range strings.Split(matched.superOptions, ",") {
		if opt == wantUID {
			hasUID = true
		}
		if opt == wantGID {
			hasGID = true
		}
		if opt == "allow_other" || strings.HasPrefix(opt, "allow_other=") {
			return kernelMountEntry{}, fmt.Errorf("fuselinux: forbidden allow_other present in super options %q", matched.superOptions)
		}
	}
	for _, opt := range strings.Split(matched.mountOptions, ",") {
		if opt == "allow_other" || strings.HasPrefix(opt, "allow_other=") {
			return kernelMountEntry{}, fmt.Errorf("fuselinux: forbidden allow_other present in mount options %q", matched.mountOptions)
		}
	}
	if !hasUID || !hasGID {
		return kernelMountEntry{}, fmt.Errorf("fuselinux: super options %q missing %s or %s", matched.superOptions, wantUID, wantGID)
	}
	return *matched, nil
}

func hasMountOption(options, want string) bool {
	for _, opt := range strings.Split(options, ",") {
		if opt == want {
			return true
		}
	}
	return false
}

// checkKernelMountTable matches the mount at mountPath against its recorded source and, once
// known, the connection's device number, so another mount at the same path is never adopted.
// The path is the canonical one of the mount; resolving it again would look through the mount.
func checkKernelMountTable(canonicalMount, expectedFSName, expectedDev string) (bool, bool) {
	entries, err := readMountInfoEntries()
	if err != nil {
		return false, false
	}
	var matched *kernelMountEntry
	for i := range entries {
		entry := &entries[i]
		if strings.HasPrefix(entry.filesystem, "fuse") && entry.mountPoint == canonicalMount {
			matched = entry
		}
	}
	if matched == nil {
		return false, false
	}
	if expectedFSName != "" && matched.source != expectedFSName {
		return true, false
	}
	if expectedDev != "" && matched.devMajorMinor != expectedDev {
		return true, false
	}
	return true, true
}

// findRecordedMount matches the mount table against a recorded identity. The source is
// unique to the view and root, and the device, once recorded, names the connection.
func findRecordedMount(rec adapter.RecordedConnection) (kernelMountEntry, recordedMountState, error) {
	entries, err := readMountInfoEntries()
	if err != nil {
		return kernelMountEntry{}, recordedMountAbsent, err
	}
	// The path was canonical when recorded. Resolving it again would stat through the mount,
	// which never returns on the wedged connection this exists to find.
	recorded := filepath.Clean(rec.MountPath)
	var matched *kernelMountEntry
	for i := range entries {
		if entries[i].mountPoint == recorded {
			matched = &entries[i]
		}
	}
	if matched == nil {
		return kernelMountEntry{}, recordedMountAbsent, nil
	}
	owner := fmt.Sprintf("user_id=%d", rec.OwnerUID)
	if matched.filesystem != "fuse."+DefaultSubtype || matched.source != rec.FSName || !hasMountOption(matched.superOptions, owner) {
		return *matched, recordedMountForeign, nil
	}
	if rec.DevMajorMinor != "" && matched.devMajorMinor != rec.DevMajorMinor {
		return *matched, recordedMountForeign, nil
	}
	return *matched, recordedMountMatches, nil
}

// servingProcessEnded proves the recorded server cannot run again. Beyond a process that is
// gone, a thread group whose every live thread has SIGKILL pending is dying: it is held only by
// threads waiting uninterruptibly on its own mount, and any of those may be the leader.
func servingProcessEnded(server adapter.ProcessIdentity) bool {
	if server.Ended() {
		return true
	}
	return threadGroupDying(filepath.Join("/proc", strconv.Itoa(server.PID)))
}

func threadGroupDying(procDir string) bool {
	tasks, err := os.ReadDir(filepath.Join(procDir, "task"))
	if err != nil || len(tasks) == 0 {
		return false
	}
	for _, task := range tasks {
		taskDir := filepath.Join(procDir, "task", task.Name())
		if state := procState(filepath.Join(taskDir, "stat")); state == "Z" || state == "X" {
			continue
		}
		pending, ok := pendingSignals(filepath.Join(taskDir, "status"))
		if !ok || pending&sigkillPendingBit == 0 {
			return false
		}
	}
	return true
}

func procState(statPath string) string {
	raw, err := os.ReadFile(statPath)
	if err != nil {
		return ""
	}
	closing := bytes.LastIndexByte(raw, ')')
	if closing < 0 {
		return ""
	}
	fields := bytes.Fields(raw[closing+1:])
	if len(fields) == 0 {
		return ""
	}
	return string(fields[0])
}

func pendingSignals(statusPath string) (uint64, bool) {
	raw, err := os.ReadFile(statusPath)
	if err != nil {
		return 0, false
	}
	for _, line := range strings.Split(string(raw), "\n") {
		if value, found := strings.CutPrefix(line, "SigPnd:"); found {
			mask, err := strconv.ParseUint(strings.TrimSpace(value), 16, 64)
			return mask, err == nil
		}
	}
	return 0, false
}

// abortConnection ends one FUSE connection through its control file, named by the minor of
// the recorded anonymous device.
func abortConnection(devMajorMinor string) error {
	major, minor, found := strings.Cut(devMajorMinor, ":")
	if !found || major != "0" {
		return fmt.Errorf("fuselinux: %q is not a FUSE connection device", devMajorMinor)
	}
	if _, err := strconv.ParseUint(minor, 10, 32); err != nil {
		return fmt.Errorf("fuselinux: %q is not a FUSE connection device: %w", devMajorMinor, err)
	}
	fd, err := unix.Open(filepath.Join(fuseConnectionsRoot, minor, "abort"), unix.O_WRONLY|unix.O_CLOEXEC, 0)
	if err != nil {
		return fmt.Errorf("fuselinux: open connection abort file: %w", err)
	}
	_, writeErr := unix.Write(fd, []byte("1"))
	return errors.Join(writeErr, unix.Close(fd))
}

func pathWithin(root, candidate string) bool {
	rel, err := filepath.Rel(root, filepath.Clean(candidate))
	return err == nil && rel != ".." && !strings.HasPrefix(rel, "../")
}

// mountPathsWithin lists every mount at or below root, of any filesystem type.
func mountPathsWithin(root string) ([]string, error) {
	entries, err := readMountInfoEntries()
	if err != nil {
		return nil, err
	}
	canonicalRoot := canonicalPath(root)
	var within []string
	for _, entry := range entries {
		if pathWithin(canonicalRoot, entry.mountPoint) {
			within = append(within, entry.mountPoint)
		}
	}
	return within, nil
}

// anyMountPathActive compares cleaned mount paths as text against /proc/self/mountinfo
// without touching the filesystem, so it cannot hang on a dead mount.
func anyMountPathActive(paths []string) (bool, error) {
	if len(paths) == 0 {
		return false, nil
	}
	entries, err := readMountInfoEntries()
	if err != nil {
		return true, err
	}
	wanted := make(map[string]struct{}, len(paths))
	for _, p := range paths {
		if p != "" {
			wanted[filepath.Clean(p)] = struct{}{}
		}
	}
	for _, entry := range entries {
		if _, ok := wanted[entry.mountPoint]; ok {
			return true, nil
		}
	}
	return false, nil
}

func connectionEnded(ctx context.Context, mountPoint string) bool {
	probeCtx, cancel := context.WithTimeout(ctx, deadMountProbeBound)
	defer cancel()
	result := make(chan error, 1)
	go func() {
		var st unix.Statfs_t
		result <- unix.Statfs(mountPoint, &st)
	}()
	select {
	case err := <-result:
		return errors.Is(err, unix.ENOTCONN)
	case <-probeCtx.Done():
		return false
	}
}

// syncMountedFilesystem writes back every dirty page of the mount holding path. It serves files
// a descriptor cannot be opened on; per-inode errors are reported only through fsync.
func syncMountedFilesystem(path string) error {
	fd, err := unix.Open(path, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return fmt.Errorf("open %s: %w", path, err)
	}
	defer func() { _ = unix.Close(fd) }()
	return unix.Syncfs(fd)
}

// mountTable keeps the last reading of the mount table. The kernel marks an open mountinfo
// file at every change of the table, so one poll tells whether the reading still holds. A
// mounted worker folder asks at each access to its Git directory.
type mountTable struct {
	mu sync.Mutex
	// fd stays outside Go's poller, which would take the mark for itself.
	fd      int
	open    bool
	entries []kernelMountEntry
}

var processMounts mountTable

// readMountInfoEntries returns the mount table as it is now. Callers must not change it.
func readMountInfoEntries() ([]kernelMountEntry, error) { return processMounts.read() }

func (t *mountTable) read() ([]kernelMountEntry, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.open && !t.changed() {
		return t.entries, nil
	}
	if !t.open {
		fd, err := unix.Open("/proc/thread-self/mountinfo", unix.O_RDONLY|unix.O_CLOEXEC, 0)
		if err != nil {
			fd, err = unix.Open("/proc/self/mountinfo", unix.O_RDONLY|unix.O_CLOEXEC, 0)
		}
		if err != nil {
			return nil, fmt.Errorf("fuselinux: open mountinfo: %w", err)
		}
		t.fd, t.open = fd, true
	}
	entries, err := readMountInfoFrom(t.fd)
	if err != nil {
		closeRawFD(t.fd)
		t.open, t.entries = false, nil
		return nil, err
	}
	t.entries = entries
	return entries, nil
}

// changed takes the kernel's mark. The table is read after it, so a later change marks again.
func (t *mountTable) changed() bool {
	poll := []unix.PollFd{{Fd: int32(t.fd), Events: unix.POLLPRI}}
	ready, err := unix.Poll(poll, 0)
	return err != nil || ready != 0
}

func readMountInfoFrom(fd int) ([]kernelMountEntry, error) {
	if _, err := unix.Seek(fd, 0, io.SeekStart); err != nil {
		return nil, fmt.Errorf("fuselinux: rewind mountinfo: %w", err)
	}
	var data []byte
	chunk := make([]byte, 64<<10)
	for {
		n, err := unix.Read(fd, chunk)
		if errors.Is(err, unix.EINTR) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("fuselinux: read mountinfo: %w", err)
		}
		if n == 0 {
			break
		}
		data = append(data, chunk[:n]...)
	}
	var out []kernelMountEntry
	scanner := bufio.NewScanner(bytes.NewReader(data))
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		if entry, ok := parseMountInfoLine(line); ok {
			out = append(out, entry)
		}
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

func parseMountInfoLine(line string) (kernelMountEntry, bool) {
	sepIdx := strings.Index(line, " - ")
	if sepIdx < 0 {
		return kernelMountEntry{}, false
	}
	left := strings.Fields(line[:sepIdx])
	right := strings.Fields(line[sepIdx+3:])
	if len(left) < 6 || len(right) < 3 {
		return kernelMountEntry{}, false
	}
	return kernelMountEntry{
		mountID:       left[0],
		devMajorMinor: left[2],
		mountPoint:    filepath.Clean(unescapeMountInfoField(left[4])),
		mountOptions:  left[5],
		filesystem:    right[0],
		source:        unescapeMountInfoField(right[1]),
		superOptions:  right[2],
	}, true
}

func unescapeMountInfoField(raw string) string {
	var b strings.Builder
	for i := 0; i < len(raw); i++ {
		if raw[i] == '\\' && i+3 < len(raw) {
			if v, err := strconv.ParseUint(raw[i+1:i+4], 8, 8); err == nil {
				b.WriteByte(byte(v))
				i += 3
				continue
			}
		}
		b.WriteByte(raw[i])
	}
	return b.String()
}

func canonicalPath(path string) string {
	clean := filepath.Clean(path)
	if resolved, err := filepath.EvalSymlinks(clean); err == nil {
		return filepath.Clean(resolved)
	}
	parent := filepath.Dir(clean)
	if resolvedParent, parentErr := filepath.EvalSymlinks(parent); parentErr == nil {
		return filepath.Join(resolvedParent, filepath.Base(clean))
	}
	return clean
}
