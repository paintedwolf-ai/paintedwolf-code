//go:build darwin || linux

package skills

import (
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"

	"github.com/lycaon/lycaon/internal/testutil"
)

func TestHostResourceRejectsSpecialFiles(t *testing.T) {
	dir := t.TempDir()
	pipe := filepath.Join(dir, "pipe")
	testutil.FailErr(t, "make pipe", unix.Mkfifo(pipe, 0o600))
	// Keep both ends open so a regression cannot strand the read in open.
	fd, err := unix.Open(pipe, unix.O_RDWR|unix.O_NONBLOCK, 0)
	testutil.FailErr(t, "hold pipe", err)
	defer func() { _ = unix.Close(fd) }()
	files := HostDirFS(dir)
	for _, host := range []string{dir, ""} {
		sk := Skill{Project: host != ""}
		sk.BindResources(files, ".", DiscoverBundledResources(files, "."), host)
		if file, err := sk.resourceFS.Open("pipe"); err == nil {
			_ = file.Close()
			t.Fatal("opened a pipe before checking its type")
		}
		if _, err := sk.ReadResource("pipe"); err == nil || sk.SourcePath("pipe") != "" {
			t.Fatal("special file admitted as a skill resource")
		}
	}
}
