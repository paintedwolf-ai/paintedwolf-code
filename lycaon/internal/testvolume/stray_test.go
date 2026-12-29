//go:build darwin

package testvolume

import (
	"errors"
	"os"
	"slices"
	"strings"
	"testing"
)

func recordingSweepOps(actions *[]string, failDetach map[string]error) sweepOps {
	return sweepOps{
		detach: func(mount string) error {
			*actions = append(*actions, "detach:"+mount)
			return failDetach[mount]
		},
		remove: func(path string) error {
			*actions = append(*actions, "remove:"+path)
			return nil
		},
		removeAll: func(dir string) error {
			*actions = append(*actions, "removeAll:"+dir)
			return nil
		},
		removeRec: func(recordPath string) error {
			*actions = append(*actions, "removeRec:"+recordPath)
			return nil
		},
	}
}

func TestSweepStraysRemovesOnlyRecordedDeadVolumes(t *testing.T) {
	info := strings.Join([]string{
		"image-path      : /System/Library/AssetsV2/com_apple_MobileAsset_MetalToolchain/AssetData/Restore/022-21521-014.dmg",
		"/dev/disk4\tGUID_partition_scheme\t",
		"/dev/disk5s1\t41504653-0000-11AA-AA11-00306543ECAC\t/private/var/run/com.apple.security.cryptexd/mnt/com.apple.MobileAsset.MetalToolchain",
		// Unrecorded image that happens to share the pwplacement- naming pattern must never be touched.
		"image-path      : /Users/someone/Desktop/pwplacement-4241.dmg",
		"/dev/disk6s1\t41504653-0000-11AA-AA11-00306543ECAC\t/Users/someone/Desktop/pwplacement-4241",
		// Recorded dead volume with an owned directory.
		"image-path      : /tmp/pwplacement-owned/pwplacement-4242.dmg",
		"/dev/disk7s1\t41504653-0000-11AA-AA11-00306543ECAC\t/tmp/pwplacement-owned/pwplacement-4242",
		// Recorded live volume must be left untouched.
		"image-path      : /tmp/pwplacement-live/pwplacement-4243.dmg",
		"/dev/disk8s1\t41504653-0000-11AA-AA11-00306543ECAC\t/tmp/pwplacement-live/pwplacement-4243",
	}, "\n")

	records := []recordedVolume{
		{
			RecordPath: "/tmp/pwplacement-registry/vol-4242.json",
			Record: volumeRecord{
				PID:      4242,
				Image:    "/tmp/pwplacement-owned/pwplacement-4242.dmg",
				Mount:    "/tmp/pwplacement-owned/pwplacement-4242",
				OwnedDir: "/tmp/pwplacement-owned",
			},
		},
		{
			RecordPath: "/tmp/pwplacement-registry/vol-4243.json",
			Record: volumeRecord{
				PID:      4243,
				Image:    "/tmp/pwplacement-live/pwplacement-4243.dmg",
				Mount:    "/tmp/pwplacement-live/pwplacement-4243",
				OwnedDir: "/tmp/pwplacement-live",
			},
		},
	}

	var actions []string
	gone := func(pid int) bool { return pid != 4243 }
	sweepStraysWith(info, records, gone, recordingSweepOps(&actions, nil))

	want := []string{
		"detach:/tmp/pwplacement-owned/pwplacement-4242",
		"remove:/tmp/pwplacement-owned/pwplacement-4242.dmg",
		"removeAll:/tmp/pwplacement-owned",
		"removeRec:/tmp/pwplacement-registry/vol-4242.json",
	}
	if !slices.Equal(actions, want) {
		t.Fatalf("actions = %v, want %v", actions, want)
	}
}

func TestSweepStraysStopsWhenDetachFails(t *testing.T) {
	info := "/dev/disk7s1\t41504653-0000-11AA-AA11-00306543ECAC\t/tmp/pwplacement-busy/pwplacement-4242"
	records := []recordedVolume{
		{
			RecordPath: "/tmp/pwplacement-registry/vol-4242.json",
			Record: volumeRecord{
				PID:      4242,
				Image:    "/tmp/pwplacement-busy/pwplacement-4242.dmg",
				Mount:    "/tmp/pwplacement-busy/pwplacement-4242",
				OwnedDir: "/tmp/pwplacement-busy",
			},
		},
	}

	var actions []string
	failDetach := map[string]error{
		"/tmp/pwplacement-busy/pwplacement-4242": errors.New("resource busy"),
	}
	sweepStraysWith(info, records, func(int) bool { return true }, recordingSweepOps(&actions, failDetach))

	want := []string{"detach:/tmp/pwplacement-busy/pwplacement-4242"}
	if !slices.Equal(actions, want) {
		t.Fatalf("actions = %v, want %v (must stop after failed detach)", actions, want)
	}
}

func TestSweepStraysNeverDeletesUnownedParentFolder(t *testing.T) {
	info := "/dev/disk7s1\t41504653-0000-11AA-AA11-00306543ECAC\t/tmp/shared-parent/pwplacement-4244"
	records := []recordedVolume{
		{
			RecordPath: "/tmp/pwplacement-registry/vol-4244.json",
			Record: volumeRecord{
				PID:   4244,
				Image: "/tmp/shared-parent/pwplacement-4244.dmg",
				Mount: "/tmp/shared-parent/pwplacement-4244",
				// OwnedDir intentionally empty: fixture did not create /tmp/shared-parent.
			},
		},
	}

	var actions []string
	sweepStraysWith(info, records, func(int) bool { return true }, recordingSweepOps(&actions, nil))

	want := []string{
		"detach:/tmp/shared-parent/pwplacement-4244",
		"remove:/tmp/shared-parent/pwplacement-4244.dmg",
		"remove:/tmp/shared-parent/pwplacement-4244",
		"removeRec:/tmp/pwplacement-registry/vol-4244.json",
	}
	if !slices.Equal(actions, want) {
		t.Fatalf("actions = %v, want %v (must not call removeAll on unowned parent)", actions, want)
	}
}

func TestProcessGoneDoesNotCountRunningProcessAsGone(t *testing.T) {
	if processGone(os.Getpid()) {
		t.Fatal("running process must not be reported as gone")
	}
	if processGone(1) {
		t.Fatal("pid 1 must not be reported as gone")
	}
	if !processGone(1 << 30) {
		t.Fatal("dead pid must be reported as gone")
	}

	// Verify sweepStraysWith leaves the running process's recorded volume untouched.
	records := []recordedVolume{
		{
			RecordPath: "/tmp/pwplacement-registry/vol-self.json",
			Record: volumeRecord{
				PID:      os.Getpid(),
				Image:    "/tmp/pwplacement-self/pwplacement-self.dmg",
				Mount:    "/tmp/pwplacement-self/pwplacement-self",
				OwnedDir: "/tmp/pwplacement-self",
			},
		},
	}
	var actions []string
	info := "/dev/disk9s1\t41504653-0000-11AA-AA11-00306543ECAC\t/tmp/pwplacement-self/pwplacement-self"
	sweepStraysWith(info, records, processGone, recordingSweepOps(&actions, nil))
	if len(actions) != 0 {
		t.Fatalf("mid-run sweep touched running process volume: %v", actions)
	}
}
