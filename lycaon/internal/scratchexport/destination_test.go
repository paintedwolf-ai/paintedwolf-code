package scratchexport

import (
	"errors"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/lycaon/lycaon/internal/scratch"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestNormalizeDestination(t *testing.T) {
	valid := []struct {
		in      string
		wantRel string
		wantDis string
		wantPar string
	}{
		{"report.json", "report.json", "$scratch/report.json", "."},
		{"sub/findings.jsonl", "sub/findings.jsonl", "$scratch/sub/findings.jsonl", "sub"},
		{"@scratch/nested/out.txt", "nested/out.txt", "$scratch/nested/out.txt", "nested"},
		{"$scratch/nested/out.txt", "nested/out.txt", "$scratch/nested/out.txt", "nested"},
		{"a/b/c.txt", "a/b/c.txt", "$scratch/a/b/c.txt", "a/b"},
	}
	for _, tc := range valid {
		got, err := scratch.NormalizeDestination(tc.in)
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
		{"$scratch", ErrInvalidDestination},
		{"$output/out.txt", ErrInvalidDestination},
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
		_, err := scratch.NormalizeDestination(tc.in)
		if !errors.Is(err, tc.want) {
			t.Errorf("NormalizeDestination(%q) err = %v, want %v", tc.in, err, tc.want)
		}
	}
}

// Every destination leaf and parent kind the scratch tree can hold gets one
// preflight answer: free regular paths pass, and occupied, non-regular, aliased,
// linked or parentless targets are refused with their own error.
func TestPreflightDestination(t *testing.T) {
	write := func(root, rel, body string) error {
		return os.WriteFile(filepath.Join(root, rel), []byte(body), 0o600)
	}
	cases := []struct {
		name     string
		dest     string
		unixOnly bool
		setup    func(root, outside string) error
		want     error
	}{
		{name: "free leaf", dest: "fresh.json", setup: func(string, string) error { return nil }},
		{name: "free leaf in subdirectory", dest: "sub/fresh.jsonl", setup: func(root, _ string) error { return os.Mkdir(filepath.Join(root, "sub"), 0o700) }},
		{name: "missing parent", dest: "missing/fresh.json", setup: func(string, string) error { return nil }, want: ErrParentMissing},
		{name: "file parent", dest: "parentfile/fresh.json", setup: func(root, _ string) error { return write(root, "parentfile", "x") }, want: ErrParentNotDirectory},
		{name: "existing regular file", dest: "existing.txt", setup: func(root, _ string) error { return write(root, "existing.txt", "keep") }, want: ErrDestinationExists},
		{name: "directory leaf", dest: "targetdir", setup: func(root, _ string) error { return os.Mkdir(filepath.Join(root, "targetdir"), 0o700) }, want: ErrNonRegularTarget},
		{name: "symlinked parent", dest: "linkdir/out.txt", unixOnly: true, setup: func(root, outside string) error {
			return os.Symlink(outside, filepath.Join(root, "linkdir"))
		}, want: ErrSymlinkComponent},
		{name: "dangling symlink leaf", dest: "linkleaf", unixOnly: true, setup: func(root, outside string) error {
			return os.Symlink(filepath.Join(outside, "dangling"), filepath.Join(root, "linkleaf"))
		}, want: ErrSymlinkComponent},
		{name: "hard-link alias", dest: "alias.txt", unixOnly: true, setup: func(root, _ string) error {
			if err := write(root, "existing.txt", "keep"); err != nil {
				return err
			}
			return os.Link(filepath.Join(root, "existing.txt"), filepath.Join(root, "alias.txt"))
		}, want: ErrHardLinkTarget},
		{name: "unix socket leaf", dest: "s.sock", unixOnly: true, setup: func(root, _ string) error {
			ln, err := net.Listen("unix", filepath.Join(root, "s.sock"))
			if err != nil {
				return err
			}
			t.Cleanup(func() { _ = ln.Close() })
			return nil
		}, want: ErrNonRegularTarget},
		{name: "FIFO leaf", dest: "pipe.fifo", unixOnly: true, setup: func(root, _ string) error {
			return makeFIFO(filepath.Join(root, "pipe.fifo"))
		}, want: ErrNonRegularTarget},
	}
	for _, tc := range cases {
		if tc.unixOnly && runtime.GOOS == "windows" {
			continue
		}
		t.Run(tc.name, func(t *testing.T) {
			// A short root keeps the socket path within the platform limit.
			root, err := os.MkdirTemp("", "pf") //nolint:usetesting // Short socket path.
			testutil.FailErr(t, "scratch root", err)
			t.Cleanup(func() { _ = os.RemoveAll(root) })
			testutil.FailErr(t, "setup "+tc.name, tc.setup(root, t.TempDir()))
			_, err = PreflightDestination(root, tc.dest)
			if !errors.Is(err, tc.want) {
				t.Fatalf("%s: PreflightDestination(%q) = %v, want %v", tc.name, tc.dest, err, tc.want)
			}
		})
	}
}

func TestDestinationPlatformEscapesAndEffectIdentity(t *testing.T) {
	t.Parallel()

	for _, bad := range []string{
		"@scratch/report.txt:ads",
		"@scratch/sub:stream/out.txt",
		"@scratch/trailing-dot.",
		"@scratch/trailing-space ",
		"@scratch/dir./out.txt",
		"@scratch/dir /out.txt",
		"@scratch/a/../b.txt",
		`@scratch/a\b.txt`,
		"C:out.txt",
	} {
		if _, err := scratch.NormalizeDestination(bad); err == nil {
			t.Errorf("NormalizeDestination(%q) succeeded, want rejection", bad)
		}
		if _, err := scratch.BuildDestinationEffect("search", bad); err == nil {
			t.Errorf("BuildDestinationEffect(%q) succeeded, want rejection", bad)
		}
	}

	effA, err := scratch.BuildDestinationEffect("search", "@scratch/reports/out.json")
	testutil.FailErr(t, "build effect A", err)
	effB, err := scratch.BuildDestinationEffect("search", "reports/out.json")
	testutil.FailErr(t, "build effect B", err)
	if effA.NormalizedPath != "$scratch/reports/out.json" || effA.RelPath != "reports/out.json" {
		t.Fatalf("unexpected effect A: %+v", effA)
	}
	if effA.BatchConflictKey != effB.BatchConflictKey || effA.GrantIdentity != effB.GrantIdentity {
		t.Fatalf("equivalent destinations diverged: A=%+v B=%+v", effA, effB)
	}
	effDistinct, err := scratch.BuildDestinationEffect("search", "@scratch/reports/other.json")
	testutil.FailErr(t, "build distinct effect", err)
	if effA.BatchConflictKey == effDistinct.BatchConflictKey || effA.GrantIdentity == effDistinct.GrantIdentity {
		t.Fatalf("distinct destinations collided: A=%+v distinct=%+v", effA, effDistinct)
	}
}
