//go:build darwin

package testvolume

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	lexec "github.com/lycaon/lycaon/internal/exec"
	"github.com/lycaon/lycaon/internal/hostprocess"
)

const hdiutilPath = "/usr/bin/hdiutil"

// volumeRecord is written to the private registry directory whenever this
// fixture creates a disk image. SweepStrays removes only paths recorded here.
type volumeRecord struct {
	PID      int    `json:"pid"`
	Image    string `json:"image"`
	Mount    string `json:"mount"`
	OwnedDir string `json:"owned_dir,omitempty"`
}

type recordedVolume struct {
	RecordPath string
	Record     volumeRecord
}

type sweepOps struct {
	detach    func(mount string) error
	remove    func(path string) error
	removeAll func(dir string) error
	removeRec func(recordPath string) error
}

// New attaches a fresh disk image. A host without hdiutil cannot run these tests.
// The second result is true when the caller should return; it never is on macOS.
func New(t *testing.T, kind Kind) (*Volume, bool) {
	t.Helper()
	if _, err := os.Stat(hdiutilPath); err != nil {
		t.Skipf("hdiutil unavailable: %v", err)
	}
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatalf("resolve temporary directory: %v", err)
	}
	image, mount := placementPaths(base)
	if err := os.Mkdir(mount, 0o750); err != nil {
		t.Fatalf("create mount point: %v", err)
	}
	// base belongs to t.TempDir(), so OwnedDir stays empty and sweep never deletes it.
	recPath, err := writeVolumeRecord(volumeRegistryDir(), volumeRecord{
		PID:   os.Getpid(),
		Image: image,
		Mount: mount,
	})
	if err != nil {
		t.Fatalf("record test volume: %v", err)
	}
	hdiutil(t, "create", "-size", "32m", "-fs", filesystemName(kind), "-volname", filepath.Base(mount), "-quiet", image)
	attach := func(t *testing.T) {
		hdiutil(t, "attach", image, "-nobrowse", "-owners", "on", "-mountpoint", mount, "-quiet")
	}
	attached := false
	v := &Volume{Root: mount, image: image}
	v.eject = func(t *testing.T) {
		if out, err := runHdiutil("detach", mount, "-quiet"); err != nil {
			t.Fatalf("eject test volume: %v: %s; this process holds %v", err, out, descriptorsUnder(mount))
		}
		attached = false
	}
	v.remount = func(t *testing.T) {
		attach(t)
		attached = true
	}
	v.Remount(t)
	t.Cleanup(func() {
		if attached {
			if out, err := runHdiutil("detach", mount, "-force", "-quiet"); err != nil {
				t.Errorf("detach test volume: %v: %s", err, out)
				return
			}
		}
		_ = os.Remove(recPath)
	})
	return v, false
}

var (
	sharedMu     sync.Mutex
	sharedMounts = map[Kind]sharedMount{}
)

// sharedMount is a shared volume with the files its process removes at the end.
type sharedMount struct {
	*Volume
	ownedDir   string
	recordPath string
}

// sharedVolume returns the one volume of a kind for this test binary, attaching
// it on first use. Movable shares the Clonable image: on macOS they are the same
// filesystem.
func sharedVolume(t *testing.T, kind Kind) (*Volume, bool) {
	t.Helper()
	if _, err := os.Stat(hdiutilPath); err != nil {
		t.Skipf("hdiutil unavailable: %v", err)
	}
	if kind != NoClone {
		kind = Clonable
	}
	sharedMu.Lock()
	defer sharedMu.Unlock()
	if v, ok := sharedMounts[kind]; ok {
		return v.Volume, false
	}
	v, err := attachSharedVolume(kind)
	if err != nil {
		t.Fatalf("attach shared test volume: %v", err)
	}
	sharedMounts[kind] = v
	return v.Volume, false
}

func attachSharedVolume(kind Kind) (sharedMount, error) {
	base, err := os.MkdirTemp("", "pwplacement-") // the mount must outlive every test in the binary
	if err != nil {
		return sharedMount{}, err
	}
	if resolved, err := filepath.EvalSymlinks(base); err == nil {
		base = resolved
	}
	attached := false
	var recPath string
	defer func() {
		if !attached {
			if recPath != "" {
				_ = os.Remove(recPath)
			}
			_ = os.RemoveAll(base)
		}
	}()
	image, mount := placementPaths(base)
	if err := os.Mkdir(mount, 0o750); err != nil {
		return sharedMount{}, err
	}
	recPath, err = writeVolumeRecord(volumeRegistryDir(), volumeRecord{
		PID:      os.Getpid(),
		Image:    image,
		Mount:    mount,
		OwnedDir: base,
	})
	if err != nil {
		return sharedMount{}, fmt.Errorf("record: %w", err)
	}
	if out, err := runHdiutil("create", "-size", "32m", "-fs", filesystemName(kind), "-volname", filepath.Base(mount), "-quiet", image); err != nil {
		return sharedMount{}, fmt.Errorf("create: %w: %s", err, out)
	}
	if out, err := runHdiutil("attach", image, "-nobrowse", "-owners", "on", "-mountpoint", mount, "-quiet"); err != nil {
		return sharedMount{}, fmt.Errorf("attach: %w: %s", err, out)
	}
	attached = true
	return sharedMount{
		Volume: &Volume{
			Root:    mount,
			image:   image,
			shared:  true,
			eject:   sharedLifecycleFatal,
			remount: sharedLifecycleFatal,
		},
		ownedDir:   base,
		recordPath: recPath,
	}, nil
}

// closeShared detaches and removes only the shared volumes owned by this
// finishing process, stopping if detach fails.
func closeShared() {
	sharedMu.Lock()
	defer sharedMu.Unlock()
	ops := realSweepOps()
	for kind, v := range sharedMounts {
		if err := ops.detach(v.Root); err != nil {
			continue
		}
		if v.image != "" {
			_ = ops.remove(v.image)
		}
		if v.ownedDir != "" && filepath.Dir(v.image) == v.ownedDir && filepath.Dir(v.Root) == v.ownedDir {
			_ = ops.removeAll(v.ownedDir)
		}
		if v.recordPath != "" {
			_ = ops.removeRec(v.recordPath)
		}
		delete(sharedMounts, kind)
	}
}

// placementPaths names the image and its mount point after the process, so any
// leftover is greppable and obviously a test artifact.
func placementPaths(base string) (image, mount string) {
	name := fmt.Sprintf("pwplacement-%d", os.Getpid())
	return filepath.Join(base, name+".dmg"), filepath.Join(base, name)
}

func filesystemName(kind Kind) string {
	if kind == NoClone {
		return "HFS+"
	}
	return "APFS"
}

func volumeRegistryDir() string {
	tmp := os.TempDir()
	if resolved, err := filepath.EvalSymlinks(tmp); err == nil {
		tmp = resolved
	}
	return filepath.Join(tmp, "pwplacement-registry")
}

func writeVolumeRecord(dir string, rec volumeRecord) (string, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	f, err := os.CreateTemp(dir, fmt.Sprintf("vol-%d-*.json", rec.PID))
	if err != nil {
		return "", err
	}
	path := f.Name()
	raw, err := json.Marshal(rec)
	if err != nil {
		_ = f.Close()
		_ = os.Remove(path)
		return "", err
	}
	if _, err := f.Write(append(raw, '\n')); err != nil {
		_ = f.Close()
		_ = os.Remove(path)
		return "", err
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(path)
		return "", err
	}
	return path, nil
}

func loadVolumeRecords(dir string) []recordedVolume {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	var out []recordedVolume
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".json") {
			continue
		}
		path := filepath.Join(dir, entry.Name())
		raw, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		var rec volumeRecord
		if err := json.Unmarshal(raw, &rec); err != nil {
			continue
		}
		if rec.PID <= 0 || (rec.Image == "" && rec.Mount == "") {
			continue
		}
		out = append(out, recordedVolume{RecordPath: path, Record: rec})
	}
	return out
}

func realSweepOps() sweepOps {
	return sweepOps{
		detach: func(mount string) error {
			_, err := runHdiutil("detach", mount, "-force", "-quiet")
			return err
		},
		remove: func(path string) error {
			return os.Remove(path)
		},
		removeAll: func(dir string) error {
			return os.RemoveAll(dir)
		},
		removeRec: func(recordPath string) error {
			return os.Remove(recordPath)
		},
	}
}

// sweepStrays detaches and removes only volumes recorded by this fixture whose
// owning process is no longer running.
func sweepStrays() {
	records := loadVolumeRecords(volumeRegistryDir())
	if len(records) == 0 {
		return
	}
	out, err := runHdiutil("info")
	if err != nil {
		return // without a listing the sweep must not guess
	}
	sweepStraysWith(string(out), records, processGone, realSweepOps())
}

// sweepStraysWith reconciles hdiutil info against explicitly recorded fixture
// volumes. It never guesses paths from hdiutil output, stops when detach fails,
// and never deletes a folder the fixture did not create.
func sweepStraysWith(info string, records []recordedVolume, gone func(int) bool, ops sweepOps) {
	mounted := attachedMounts(info)
	for _, entry := range records {
		rec := entry.Record
		if !gone(rec.PID) {
			continue
		}
		if rec.Mount != "" && mounted[rec.Mount] {
			if err := ops.detach(rec.Mount); err != nil {
				// Stop for this record: never delete an image or directory while still mounted.
				continue
			}
		}
		if rec.Image != "" {
			_ = ops.remove(rec.Image)
		}
		if rec.OwnedDir != "" &&
			(rec.Image == "" || filepath.Dir(rec.Image) == rec.OwnedDir) &&
			(rec.Mount == "" || filepath.Dir(rec.Mount) == rec.OwnedDir) {
			_ = ops.removeAll(rec.OwnedDir)
		} else if rec.Mount != "" {
			// Only remove the empty mount directory itself, never its parent folder.
			_ = ops.remove(rec.Mount)
		}
		if entry.RecordPath != "" {
			_ = ops.removeRec(entry.RecordPath)
		}
	}
}

// attachedMounts extracts all currently mounted paths from hdiutil info output.
func attachedMounts(info string) map[string]bool {
	mounts := map[string]bool{}
	for _, line := range strings.Split(info, "\n") {
		if mount, ok := mountLine(line); ok {
			mounts[mount] = true
		}
	}
	return mounts
}

func mountLine(line string) (string, bool) {
	fields := strings.Split(line, "\t")
	if len(fields) < 3 || !strings.HasPrefix(fields[0], "/dev/") {
		return "", false
	}
	mount := strings.TrimSpace(fields[len(fields)-1])
	return mount, strings.HasPrefix(mount, "/")
}

// processGone reports whether a pid belongs to a process that is no longer
// running. The current running process is never reported as gone.
func processGone(pid int) bool {
	if pid <= 0 || pid == os.Getpid() {
		return false
	}
	return !hostprocess.ProcessExists(pid)
}

// RemountIgnoringOwnership mounts the volume the way external disks commonly are.
func (v *Volume) RemountIgnoringOwnership(t *testing.T) {
	t.Helper()
	v.Eject(t)
	hdiutil(t, "attach", v.image, "-nobrowse", "-owners", "off", "-mountpoint", v.Root, "-quiet")
	t.Cleanup(func() { _, _ = runHdiutil("detach", v.Root, "-force", "-quiet") })
}

// MakeReadOnly remounts the volume read-only.
func (v *Volume) MakeReadOnly(t *testing.T) {
	t.Helper()
	v.Eject(t)
	hdiutil(t, "attach", v.image, "-nobrowse", "-readonly", "-owners", "on", "-mountpoint", v.Root, "-quiet")
	t.Cleanup(func() { _, _ = runHdiutil("detach", v.Root, "-force", "-quiet") })
}

func hdiutil(t *testing.T, args ...string) {
	t.Helper()
	if out, err := runHdiutil(args...); err != nil {
		t.Fatalf("hdiutil %v: %v: %s", args, err, out)
	}
}

func runHdiutil(args ...string) ([]byte, error) {
	out, code, err := lexec.Run(context.Background(), hdiutilPath, args, lexec.ExecOpts{Launch: lexec.HostLaunch("test volume"), Timeout: 2 * time.Minute})
	if err == nil && code != 0 {
		err = fmt.Errorf("exit %d", code)
	}
	return out, err
}

// descriptorsUnder lists this process's open files inside root, which is what keeps a volume busy.
func descriptorsUnder(root string) []string {
	out, _, err := lexec.Run(context.Background(), "/usr/sbin/lsof", []string{"-n", "-P", "-Fn", "-p", strconv.Itoa(os.Getpid())},
		lexec.ExecOpts{Launch: lexec.HostLaunch("test volume"), Timeout: time.Minute})
	if err != nil {
		return []string{"lsof: " + err.Error()}
	}
	var held []string
	for line := range strings.SplitSeq(string(out), "\n") {
		if name, ok := strings.CutPrefix(line, "n"); ok && (name == root || strings.HasPrefix(name, root+"/")) {
			held = append(held, name)
		}
	}
	return held
}
