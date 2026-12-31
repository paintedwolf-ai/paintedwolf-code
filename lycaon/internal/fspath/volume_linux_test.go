package fspath

import (
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

func TestVolumesFollowTheMountTable(t *testing.T) {
	points := parseMountPoints(`22 1 8:1 / / rw - ext4 /dev/sda1 rw
23 22 0:5 / /mnt/My\040Disk rw - ext4 /dev/sdb1 rw
24 22 0:6 / /home/x/project/share rw - nfs server:/share rw
25 24 0:7 / /home/x/project/share/inner rw - tmpfs tmpfs rw
26 22 0:8 / /home/x/project/share rw - nfs server:/share rw
`)
	for _, tc := range []struct{ below, path, want string }{
		{"/home/x/project", "/home/x/project", "/"},
		{"/home/x/project", "/home/x/project/shared/a", "/"},
		{"/home/x/project", "/home/x/project/share", "/home/x/project/share"},
		{"/home/x/project", "/home/x/project/share/a", "/home/x/project/share"},
		{"/home/x/project", "/home/x/project/share/inner/a", "/home/x/project/share/inner"},
		{"/home/x/project/share", "/home/x/project/share/a", "/home/x/project/share"},
		{"/mnt/My Disk/project", "/mnt/My Disk/project/a", "/mnt/My Disk"},
		{"/mnt/My Diskette", "/mnt/My Diskette/a", "/"},
	} {
		if got := NewVolumes(points, tc.below).Of(tc.path); got != tc.want {
			t.Errorf("volume of %s below %s = %q, want %q", tc.path, tc.below, got, tc.want)
		}
	}
	mounted, err := MountPoints()
	testutil.FailErr(t, "read the mount table", err)
	if !slices.Contains(mounted, "/proc") {
		t.Fatalf("the mount table %v lacks /proc", mounted)
	}
}

func TestParseMountPointsSplitsOnlyOnASCIISpace(t *testing.T) {
	nbspMount := "/mnt/My\u00a0Disk"
	points := parseMountPoints("22 1 8:1 / / rw - ext4 /dev/sda1 rw\n" +
		"23 22 0:5 / /mnt/My rw - ext4 /dev/sdb1 rw\n" +
		"24 22 0:6 / " + nbspMount + " rw - ext4 /dev/sdc1 rw\n")
	if !slices.Contains(points, nbspMount) {
		t.Fatalf("parseMountPoints = %q, want %q", points, nbspMount)
	}
	vols := NewVolumes(points, "/")
	if got := vols.Of(nbspMount + "/file.txt"); got != nbspMount {
		t.Fatalf("volume of %q = %q, want %q", nbspMount+"/file.txt", got, nbspMount)
	}
	if got := vols.Of("/mnt/My/file.txt"); got != "/mnt/My" {
		t.Fatalf("volume of /mnt/My/file.txt = %q, want /mnt/My", got)
	}
}
