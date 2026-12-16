package scratchexport

import (
	"errors"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

func TestNormalizeDestination(t *testing.T) {
	valid := []struct {
		in      string
		wantRel string
		wantDis string
		wantPar string
	}{
		{"report.json", "report.json", "@scratch/report.json", "."},
		{"sub/findings.jsonl", "sub/findings.jsonl", "@scratch/sub/findings.jsonl", "sub"},
		{"@scratch/nested/out.txt", "nested/out.txt", "@scratch/nested/out.txt", "nested"},
		{"a/b/c.txt", "a/b/c.txt", "@scratch/a/b/c.txt", "a/b"},
	}
	for _, tc := range valid {
		got, err := NormalizeDestination(tc.in)
		testutil.FailErr(t, "NormalizeDestination "+tc.in, err)
		if got.RelPath != tc.wantRel || got.DisplayPath != tc.wantDis || got.ParentRel != tc.wantPar {
			t.Fatalf("NormalizeDestination(%q) = %+v, want rel=%q display=%q parent=%q", tc.in, got, tc.wantRel, tc.wantDis, tc.wantPar)
		}
	}

	invalid := []struct {
		in   string
		want error
	}{
		{"", ErrInvalidDestination},
		{"   ", ErrInvalidDestination},
		{" leading.txt", ErrInvalidDestination},
		{"trailing.txt ", ErrInvalidDestination},
		{"/etc/passwd", ErrInvalidDestination},
		{"@scratch//etc/passwd", ErrInvalidDestination},
		{"@scratch", ErrInvalidDestination},
		{"@output/body.txt", ErrInvalidDestination},
		{"@repo/file.go", ErrInvalidDestination},
		{"C:/windows/file.txt", ErrInvalidDestination},
		{`sub\file.txt`, ErrInvalidDestination},
		{"a\x00b.txt", ErrInvalidDestination},
		{"a\nb.txt", ErrInvalidDestination},
		{"..", ErrInvalidDestination},
		{"../escape.txt", ErrInvalidDestination},
		{"sub/../escape.txt", ErrInvalidDestination},
		{"./out.txt", ErrInvalidDestination},
		{"sub//out.txt", ErrInvalidDestination},
		{"sub/", ErrInvalidDestination},
		{".tmp/file.txt", ErrReservedPath},
		{"@scratch/.tmp/file.txt", ErrReservedPath},
		{".pw-export/intents/x.json", ErrReservedPath},
		{"sub/.lycaon-tmp-1234", ErrReservedPath},
	}
	for _, tc := range invalid {
		_, err := NormalizeDestination(tc.in)
		if !errors.Is(err, tc.want) {
			t.Errorf("NormalizeDestination(%q) err = %v, want %v", tc.in, err, tc.want)
		}
	}
}

func TestPreflightDestination(t *testing.T) {
	scratchRoot := t.TempDir()
	outside := t.TempDir()

	// Create existing subdirectory, regular file, directory target, symlinks, hard link.
	testutil.FailErr(t, "mkdir sub", os.Mkdir(filepath.Join(scratchRoot, "sub"), 0o700))
	testutil.FailErr(t, "write existing", os.WriteFile(filepath.Join(scratchRoot, "existing.txt"), []byte("keep"), 0o600))
	testutil.FailErr(t, "mkdir targetdir", os.Mkdir(filepath.Join(scratchRoot, "targetdir"), 0o700))
	testutil.FailErr(t, "write parentfile", os.WriteFile(filepath.Join(scratchRoot, "parentfile"), []byte("x"), 0o600))

	// Valid unoccupied destinations.
	if _, err := PreflightDestination(scratchRoot, "fresh.json"); err != nil {
		t.Fatalf("fresh.json preflight failed: %v", err)
	}
	if _, err := PreflightDestination(scratchRoot, "sub/fresh.jsonl"); err != nil {
		t.Fatalf("sub/fresh.jsonl preflight failed: %v", err)
	}

	// Missing parent directory must fail.
	if _, err := PreflightDestination(scratchRoot, "missing/fresh.json"); !errors.Is(err, ErrParentMissing) {
		t.Fatalf("missing parent err = %v, want ErrParentMissing", err)
	}
	// Non-directory parent must fail.
	if _, err := PreflightDestination(scratchRoot, "parentfile/fresh.json"); !errors.Is(err, ErrParentNotDirectory) {
		t.Fatalf("file parent err = %v, want ErrParentNotDirectory", err)
	}
	// Existing regular file must fail.
	if _, err := PreflightDestination(scratchRoot, "existing.txt"); !errors.Is(err, ErrDestinationExists) {
		t.Fatalf("existing file err = %v, want ErrDestinationExists", err)
	}
	// Existing directory at leaf must fail.
	if _, err := PreflightDestination(scratchRoot, "targetdir"); !errors.Is(err, ErrNonRegularTarget) {
		t.Fatalf("directory leaf err = %v, want ErrNonRegularTarget", err)
	}

	if runtime.GOOS == "windows" {
		return
	}

	// Intermediate symlink directory must fail.
	testutil.FailErr(t, "symlink dir", os.Symlink(outside, filepath.Join(scratchRoot, "linkdir")))
	if _, err := PreflightDestination(scratchRoot, "linkdir/out.txt"); !errors.Is(err, ErrSymlinkComponent) {
		t.Fatalf("intermediate symlink err = %v, want ErrSymlinkComponent", err)
	}

	// Leaf symlink (even dangling) must fail.
	testutil.FailErr(t, "symlink leaf", os.Symlink(filepath.Join(outside, "dangling"), filepath.Join(scratchRoot, "linkleaf")))
	if _, err := PreflightDestination(scratchRoot, "linkleaf"); !errors.Is(err, ErrSymlinkComponent) {
		t.Fatalf("leaf symlink err = %v, want ErrSymlinkComponent", err)
	}

	// Hard-link alias (Links > 1) must fail with ErrHardLinkTarget.
	testutil.FailErr(t, "hard link", os.Link(filepath.Join(scratchRoot, "existing.txt"), filepath.Join(scratchRoot, "alias.txt")))
	if _, err := PreflightDestination(scratchRoot, "alias.txt"); !errors.Is(err, ErrHardLinkTarget) {
		t.Fatalf("hard-link target err = %v, want ErrHardLinkTarget", err)
	}

	// Unix socket at leaf must fail with ErrNonRegularTarget.
	sockPath := filepath.Join(scratchRoot, "s.sock")
	if len(sockPath) < 100 {
		ln, err := net.Listen("unix", sockPath)
		testutil.FailErr(t, "listen unix socket", err)
		defer func() { _ = ln.Close() }()
		if _, err := PreflightDestination(scratchRoot, "s.sock"); !errors.Is(err, ErrNonRegularTarget) {
			t.Fatalf("socket target err = %v, want ErrNonRegularTarget", err)
		}
	}
}
