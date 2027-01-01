package pathgrant_test

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/pathgrant"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/floortest"
)

// assertI3 checks systemic invariant I3 on any Subject:
// - Rungs[0] == Subject.Path (canonical)
// - When Exact: len(Rungs) == 1
// - When not Exact: each Rungs[i+1] == filepath.Dir(Rungs[i]) and last is "/"
func assertI3(t *testing.T, s pathgrant.Subject) {
	t.Helper()
	if len(s.Rungs) == 0 {
		t.Fatalf("Subject.Rungs is empty for %+v", s)
	}
	if s.Rungs[0] != s.Path {
		t.Errorf("Rungs[0] = %q, want Path %q", s.Rungs[0], s.Path)
	}
	if s.Exact {
		if len(s.Rungs) != 1 {
			t.Errorf("Exact subject %q has %d rungs (%v), want 1", s.Path, len(s.Rungs), s.Rungs)
		}
		return
	}
	for i := 0; i < len(s.Rungs)-1; i++ {
		wantParent := filepath.Dir(s.Rungs[i])
		if s.Rungs[i+1] != wantParent {
			t.Errorf("Rungs[%d] = %q, want strict parent %q of %q", i+1, s.Rungs[i+1], wantParent, s.Rungs[i])
		}
		if s.Rungs[i+1] == s.Rungs[i] {
			t.Errorf("Rungs[%d] duplicates previous rung %q", i+1, s.Rungs[i])
		}
	}
	last := s.Rungs[len(s.Rungs)-1]
	if filepath.Dir(last) != last {
		t.Errorf("last rung = %q, want filesystem root", last)
	}
}

// TestSubjectI3Property verifies invariant I3 across every structured input kind,
// with bundled key-material and credential-store packs loaded.
//
//nolint:funlen // One randomized property over every subject input.
func TestSubjectI3Property(t *testing.T) {
	floortest.UseBundled(t)

	home := pathgrant.Canonical(t.TempDir())
	t.Setenv("HOME", home)

	existingDir := filepath.Join(home, "work", "sub")
	testutil.FailErr(t, "mkdir existingDir", os.MkdirAll(existingDir, 0o755))
	existingFile := filepath.Join(existingDir, "notes.txt")
	testutil.FailErr(t, "write existingFile", os.WriteFile(existingFile, []byte("ok"), 0o644))

	sshDir := filepath.Join(home, ".ssh")
	testutil.FailErr(t, "mkdir .ssh", os.MkdirAll(sshDir, 0o700))
	sshKey := filepath.Join(sshDir, "id_ed25519")
	testutil.FailErr(t, "write sshKey", os.WriteFile(sshKey, []byte("key"), 0o600))

	awsDir := filepath.Join(home, ".aws")
	testutil.FailErr(t, "mkdir .aws", os.MkdirAll(awsDir, 0o700))
	awsCreds := filepath.Join(awsDir, "credentials")
	testutil.FailErr(t, "write awsCreds", os.WriteFile(awsCreds, []byte("creds"), 0o600))

	netrc := filepath.Join(home, ".netrc")
	testutil.FailErr(t, "write netrc", os.WriteFile(netrc, []byte("netrc"), 0o600))

	missingDeep := filepath.Join(home, "new_a", "new_b", "out.txt")
	missingFolder := filepath.Join(home, "new_dir_a", "new_dir_b")

	cases := []struct {
		name       string
		req        pathgrant.SubjectRequest
		wantPath   string
		wantFolder bool
		wantAccess pathgrant.Access
		wantExact  bool
		wantCreate []string
	}{
		{
			name:       "output redirect ordinary existing",
			req:        pathgrant.SubjectRequest{Kind: pathgrant.InputOutputRedirect, Path: existingFile},
			wantPath:   existingFile,
			wantFolder: false,
			wantAccess: pathgrant.AccessWrite,
			wantExact:  false,
			wantCreate: nil,
		},
		{
			name:       "output redirect missing nested file",
			req:        pathgrant.SubjectRequest{Kind: pathgrant.InputOutputRedirect, Path: missingDeep},
			wantPath:   missingDeep,
			wantFolder: false,
			wantAccess: pathgrant.AccessWrite,
			wantExact:  false,
			wantCreate: []string{
				filepath.Join(home, "new_a"),
				filepath.Join(home, "new_a", "new_b"),
				missingDeep,
			},
		},
		{
			name:       "input redirect ordinary",
			req:        pathgrant.SubjectRequest{Kind: pathgrant.InputInputRedirect, Path: existingFile},
			wantPath:   existingFile,
			wantFolder: false,
			wantAccess: pathgrant.AccessRead,
			wantExact:  false,
			wantCreate: nil,
		},
		{
			name:       "input redirect key material",
			req:        pathgrant.SubjectRequest{Kind: pathgrant.InputInputRedirect, Path: sshKey},
			wantPath:   sshKey,
			wantFolder: false,
			wantAccess: pathgrant.AccessRead,
			wantExact:  true,
			wantCreate: nil,
		},
		{
			name:       "file tool write file",
			req:        pathgrant.SubjectRequest{Kind: pathgrant.InputFileTool, Path: existingFile, Access: pathgrant.AccessWrite, Folder: false},
			wantPath:   existingFile,
			wantFolder: false,
			wantAccess: pathgrant.AccessWrite,
			wantExact:  false,
			wantCreate: nil,
		},
		{
			name:       "file tool mkdir missing folder",
			req:        pathgrant.SubjectRequest{Kind: pathgrant.InputFileTool, Path: missingFolder, Access: pathgrant.AccessWrite, Folder: true},
			wantPath:   missingFolder,
			wantFolder: true,
			wantAccess: pathgrant.AccessWrite,
			wantExact:  false,
			wantCreate: []string{
				filepath.Join(home, "new_dir_a"),
				missingFolder,
			},
		},
		{
			name:       "file tool read folder",
			req:        pathgrant.SubjectRequest{Kind: pathgrant.InputFileTool, Path: existingDir, Access: pathgrant.AccessRead, Folder: true},
			wantPath:   existingDir,
			wantFolder: true,
			wantAccess: pathgrant.AccessRead,
			wantExact:  false,
			wantCreate: nil,
		},
		{
			name:       "capability_request write_root existing dir",
			req:        pathgrant.SubjectRequest{Kind: pathgrant.InputCapabilityRequest, Path: existingDir, Access: pathgrant.AccessWrite},
			wantPath:   existingDir,
			wantFolder: true,
			wantAccess: pathgrant.AccessWrite,
			wantExact:  false,
			wantCreate: nil,
		},
		{
			name:       "capability_request write_root trailing slash missing dir",
			req:        pathgrant.SubjectRequest{Kind: pathgrant.InputCapabilityRequest, Path: missingFolder + "/", Access: pathgrant.AccessWrite},
			wantPath:   missingFolder,
			wantFolder: true,
			wantAccess: pathgrant.AccessWrite,
			wantExact:  false,
			wantCreate: []string{
				filepath.Join(home, "new_dir_a"),
				missingFolder,
			},
		},
		{
			name:       "capability_request write_root missing file",
			req:        pathgrant.SubjectRequest{Kind: pathgrant.InputCapabilityRequest, Path: missingDeep, Access: pathgrant.AccessWrite},
			wantPath:   missingDeep,
			wantFolder: false,
			wantAccess: pathgrant.AccessWrite,
			wantExact:  false,
			wantCreate: []string{
				filepath.Join(home, "new_a"),
				filepath.Join(home, "new_a", "new_b"),
				missingDeep,
			},
		},
		{
			name:       "capability_request write_root key material file",
			req:        pathgrant.SubjectRequest{Kind: pathgrant.InputCapabilityRequest, Path: sshKey, Access: pathgrant.AccessWrite},
			wantPath:   sshKey,
			wantFolder: false,
			wantAccess: pathgrant.AccessWrite,
			wantExact:  true,
			wantCreate: nil,
		},
		{
			name:       "capability_request write_root key material folder",
			req:        pathgrant.SubjectRequest{Kind: pathgrant.InputCapabilityRequest, Path: sshDir, Access: pathgrant.AccessWrite},
			wantPath:   sshDir,
			wantFolder: true,
			wantAccess: pathgrant.AccessWrite,
			wantExact:  true,
			wantCreate: nil,
		},
		{
			name:       "capability_request write_root aws credentials",
			req:        pathgrant.SubjectRequest{Kind: pathgrant.InputCapabilityRequest, Path: awsCreds, Access: pathgrant.AccessWrite},
			wantPath:   awsCreds,
			wantFolder: false,
			wantAccess: pathgrant.AccessWrite,
			wantExact:  true,
			wantCreate: nil,
		},
		{
			name:       "capability_request write_root netrc",
			req:        pathgrant.SubjectRequest{Kind: pathgrant.InputCapabilityRequest, Path: netrc, Access: pathgrant.AccessWrite},
			wantPath:   netrc,
			wantFolder: false,
			wantAccess: pathgrant.AccessWrite,
			wantExact:  true,
			wantCreate: nil,
		},
		{
			name:       "capability_request read_path tilde spelling",
			req:        pathgrant.SubjectRequest{Kind: pathgrant.InputCapabilityRequest, Path: "~/.ssh/id_ed25519", Access: pathgrant.AccessRead},
			wantPath:   sshKey,
			wantFolder: false,
			wantAccess: pathgrant.AccessRead,
			wantExact:  true,
			wantCreate: nil,
		},
		{
			name:       "boundary refusal file",
			req:        pathgrant.SubjectRequest{Kind: pathgrant.InputBoundaryRefusal, Path: missingDeep, Access: pathgrant.AccessWrite, Folder: false},
			wantPath:   missingDeep,
			wantFolder: false,
			wantAccess: pathgrant.AccessWrite,
			wantExact:  false,
			wantCreate: []string{
				filepath.Join(home, "new_a"),
				filepath.Join(home, "new_a", "new_b"),
				missingDeep,
			},
		},
		{
			name:       "boundary refusal folder",
			req:        pathgrant.SubjectRequest{Kind: pathgrant.InputBoundaryRefusal, Path: missingFolder, Access: pathgrant.AccessWrite, Folder: true},
			wantPath:   missingFolder,
			wantFolder: true,
			wantAccess: pathgrant.AccessWrite,
			wantExact:  false,
			wantCreate: []string{
				filepath.Join(home, "new_dir_a"),
				missingFolder,
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s, err := pathgrant.BuildSubject(tc.req)
			testutil.FailErr(t, "BuildSubject", err)
			assertI3(t, s)

			if s.Path != tc.wantPath {
				t.Errorf("Path = %q, want %q", s.Path, tc.wantPath)
			}
			if s.Folder != tc.wantFolder {
				t.Errorf("Folder = %v, want %v", s.Folder, tc.wantFolder)
			}
			if s.Access != tc.wantAccess {
				t.Errorf("Access = %q, want %q", s.Access, tc.wantAccess)
			}
			if s.Exact != tc.wantExact {
				t.Errorf("Exact = %v, want %v", s.Exact, tc.wantExact)
			}
			if !slices.Equal(s.Create, tc.wantCreate) {
				t.Errorf("Create = %v, want %v", s.Create, tc.wantCreate)
			}
		})
	}
}

func TestSubjectRequestedSpellingPreservedWhenDifferent(t *testing.T) {
	home := pathgrant.Canonical(t.TempDir())
	t.Setenv("HOME", home)

	s, err := pathgrant.CapabilityRequestSubject("~/notes.txt", pathgrant.AccessWrite)
	testutil.FailErr(t, "BuildSubject", err)
	if s.Path != filepath.Join(home, "notes.txt") {
		t.Fatalf("Path = %q, want %q", s.Path, filepath.Join(home, "notes.txt"))
	}
	if s.Requested != "~/notes.txt" {
		t.Fatalf("Requested = %q, want %q", s.Requested, "~/notes.txt")
	}

	s2, err := pathgrant.CapabilityRequestSubject(filepath.Join(home, "notes.txt"), pathgrant.AccessWrite)
	testutil.FailErr(t, "BuildSubject canonical", err)
	if s2.Requested != "" {
		t.Fatalf("Requested = %q, want empty when spelling matches canonical", s2.Requested)
	}
}

// TestSubjectMaxCanonicalPathBytes verifies D23: canonical paths over 1023 bytes
// are refused with a typed code before any card is built.
func TestSubjectMaxCanonicalPathBytes(t *testing.T) {
	base := pathgrant.Canonical(t.TempDir())

	// Build a path of exactly 1023 bytes using components <= 100 bytes each
	// so every component stays well below POSIX NAME_MAX (255).
	exactPath := base
	for len(exactPath) < pathgrant.MaxCanonicalPathBytes {
		rem := pathgrant.MaxCanonicalPathBytes - len(exactPath) - 1
		segLen := min(rem, 100)
		if rem-segLen == 1 {
			segLen--
		}
		exactPath = filepath.Join(exactPath, strings.Repeat("a", segLen))
	}
	if len(exactPath) != pathgrant.MaxCanonicalPathBytes {
		t.Fatalf("fixture length = %d, want %d", len(exactPath), pathgrant.MaxCanonicalPathBytes)
	}
	s, err := pathgrant.OutputRedirectSubject(exactPath)
	testutil.FailErr(t, "1023-byte path should succeed", err)
	assertI3(t, s)

	// Build a path of 1024 bytes: must fail with ErrCodePathTooLong.
	overPath := exactPath + "b"
	_, err = pathgrant.OutputRedirectSubject(overPath)
	code, ok := pathgrant.SubjectErrorCodeOf(err)
	if !ok || code != pathgrant.ErrCodePathTooLong {
		t.Fatalf("1024-byte path error = %v (code=%q ok=%v), want %q", err, code, ok, pathgrant.ErrCodePathTooLong)
	}

	// Past the system's own limit the path has no canonical name, and the reason stays the same.
	for len(overPath) <= 4096 {
		overPath = filepath.Join(overPath, strings.Repeat("a", 100))
	}
	_, err = pathgrant.OutputRedirectSubject(overPath)
	if !pathgrant.IsPathTooLong(err) {
		t.Fatalf("%d-byte path error = %v, want %q", len(overPath), err, pathgrant.ErrCodePathTooLong)
	}

	// Non-absolute path: must fail with ErrCodeNotAbsolute.
	_, err = pathgrant.OutputRedirectSubject("relative/path.txt")
	code, ok = pathgrant.SubjectErrorCodeOf(err)
	if !ok || code != pathgrant.ErrCodeNotAbsolute {
		t.Fatalf("relative path error = %v (code=%q ok=%v), want %q", err, code, ok, pathgrant.ErrCodeNotAbsolute)
	}
}

func TestSubjectFileCreationModeAndIsFile(t *testing.T) {
	floortest.UseBundled(t)
	home := pathgrant.Canonical(t.TempDir())
	t.Setenv("HOME", home)
	testutil.FailErr(t, "mkdir .ssh", os.MkdirAll(filepath.Join(home, ".ssh"), 0o700))

	ord, err := pathgrant.OutputRedirectSubject(filepath.Join(home, "newdir", "out.txt"))
	testutil.FailErr(t, "ordinary subject", err)
	if ord.FileCreationMode() != 0o666 {
		t.Errorf("ordinary FileCreationMode = %o, want 0666", ord.FileCreationMode())
	}
	if len(ord.Create) != 2 {
		t.Fatalf("Create = %v, want 2 entries", ord.Create)
	}
	if ord.CreationIsFile(ord.Create[0]) {
		t.Errorf("CreationIsFile(%q) = true, want false for missing parent", ord.Create[0])
	}
	if !ord.CreationIsFile(ord.Create[1]) {
		t.Errorf("CreationIsFile(%q) = false, want true for missing file", ord.Create[1])
	}

	key, err := pathgrant.OutputRedirectSubject(filepath.Join(home, ".ssh", "new_key"))
	testutil.FailErr(t, "key subject", err)
	if key.FileCreationMode() != 0o600 {
		t.Errorf("key FileCreationMode = %o, want 0600", key.FileCreationMode())
	}
	if !key.Exact {
		t.Errorf("key Exact = false, want true")
	}
}

func TestFileToolSubjectDecidesFolderFromToolIdentityAndDisk(t *testing.T) {
	dir := pathgrant.Canonical(t.TempDir())
	existingFile := filepath.Join(dir, "file.txt")
	testutil.FailErr(t, "seed file", os.WriteFile(existingFile, []byte("x"), 0o644))
	missingDir := filepath.Join(dir, "newdir")
	missingFile := filepath.Join(dir, "new.txt")
	notExists := false

	for _, tc := range []struct {
		name       string
		tool, path string
		access     pathgrant.Access
		exists     *bool
		wantFolder bool
	}{
		{"mkdir missing folder", "mkdir", missingDir, pathgrant.AccessWrite, &notExists, true},
		{"list_dir existing dir", "list_dir", dir, pathgrant.AccessRead, nil, true},
		{"list_dir existing file", "list_dir", existingFile, pathgrant.AccessRead, nil, false},
		{"list_dir nothing", "list_dir", missingDir, pathgrant.AccessRead, nil, false},
		{"grep existing dir", "grep", dir, pathgrant.AccessRead, nil, true},
		{"read existing file", "read", existingFile, pathgrant.AccessRead, nil, false},
		{"write missing file", "write", missingFile, pathgrant.AccessWrite, &notExists, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, err := pathgrant.FileToolSubject(tc.tool, tc.path, tc.access, tc.exists)
			testutil.FailErr(t, "FileToolSubject", err)
			if s.Folder != tc.wantFolder {
				t.Fatalf("Folder = %v, want %v", s.Folder, tc.wantFolder)
			}
		})
	}
}

// TestSixMockupScenarioFixtures exercises the six UA02/UA05 mockup scenarios
// through pathgrant.BuildSubject with bundled floor packs installed.
func TestSixMockupScenarioFixtures(t *testing.T) {
	floortest.UseBundled(t)

	home := pathgrant.Canonical(t.TempDir())
	t.Setenv("HOME", home)
	tmpAliasRoot := pathgrant.Canonical(t.TempDir())
	testutil.FailErr(t, "mkdir docs/notes", os.MkdirAll(filepath.Join(home, "Documents", "notes"), 0o755))
	testutil.FailErr(t, "seed todo.md", os.WriteFile(filepath.Join(home, "Documents", "notes", "todo.md"), []byte("- item\n"), 0o644))
	testutil.FailErr(t, "mkdir Downloads", os.MkdirAll(filepath.Join(home, "Downloads"), 0o755))
	testutil.FailErr(t, "seed report.csv", os.WriteFile(filepath.Join(home, "Downloads", "report.csv"), []byte("a,b\n"), 0o644))
	testutil.FailErr(t, "mkdir .swiftpm", os.MkdirAll(filepath.Join(home, ".swiftpm"), 0o755))
	testutil.FailErr(t, "mkdir TemporaryItems", os.MkdirAll(filepath.Join(tmpAliasRoot, "TemporaryItems"), 0o755))
	testutil.FailErr(t, "mkdir .ssh", os.MkdirAll(filepath.Join(home, ".ssh"), 0o700))

	scenarios := []struct {
		id         string
		reqs       []pathgrant.SubjectRequest
		wantFolder []bool
		wantExact  []bool
		wantCreate []bool
	}{
		{
			id:         "redirect",
			reqs:       []pathgrant.SubjectRequest{{Kind: pathgrant.InputOutputRedirect, Path: filepath.Join(tmpAliasRoot, "pw-ua", "notes.txt")}},
			wantFolder: []bool{false},
			wantExact:  []bool{false},
			wantCreate: []bool{true},
		},
		{
			id:         "mkdir",
			reqs:       []pathgrant.SubjectRequest{{Kind: pathgrant.InputFileTool, Path: filepath.Join(tmpAliasRoot, "pw-ua"), Access: pathgrant.AccessWrite, Folder: true}},
			wantFolder: []bool{true},
			wantExact:  []bool{false},
			wantCreate: []bool{true},
		},
		{
			id:         "native",
			reqs:       []pathgrant.SubjectRequest{{Kind: pathgrant.InputFileTool, Path: "~/Documents/notes/todo.md", Access: pathgrant.AccessWrite, Folder: false}},
			wantFolder: []bool{false},
			wantExact:  []bool{false},
			wantCreate: []bool{false},
		},
		{
			id:         "read",
			reqs:       []pathgrant.SubjectRequest{{Kind: pathgrant.InputFileTool, Path: "~/Downloads/report.csv", Access: pathgrant.AccessRead, Folder: false}},
			wantFolder: []bool{false},
			wantExact:  []bool{false},
			wantCreate: []bool{false},
		},
		{
			id: "declared",
			reqs: []pathgrant.SubjectRequest{
				{Kind: pathgrant.InputCapabilityRequest, Path: "~/.swiftpm", Access: pathgrant.AccessWrite},
				{Kind: pathgrant.InputCapabilityRequest, Path: filepath.Join(tmpAliasRoot, "TemporaryItems"), Access: pathgrant.AccessWrite},
			},
			wantFolder: []bool{true, true},
			wantExact:  []bool{false, false},
			wantCreate: []bool{false, false},
		},
		{
			id:         "key",
			reqs:       []pathgrant.SubjectRequest{{Kind: pathgrant.InputCapabilityRequest, Path: "~/.ssh/deploy_ed25519", Access: pathgrant.AccessWrite}},
			wantFolder: []bool{false},
			wantExact:  []bool{true},
			wantCreate: []bool{true},
		},
	}

	for _, sc := range scenarios {
		t.Run(sc.id, func(t *testing.T) {
			for i, req := range sc.reqs {
				s, err := pathgrant.BuildSubject(req)
				testutil.FailErr(t, "BuildSubject "+sc.id, err)
				assertI3(t, s)
				if s.Folder != sc.wantFolder[i] {
					t.Errorf("Folder = %v, want %v", s.Folder, sc.wantFolder[i])
				}
				if s.Exact != sc.wantExact[i] {
					t.Errorf("Exact = %v, want %v", s.Exact, sc.wantExact[i])
				}
				if (len(s.Create) > 0) != sc.wantCreate[i] {
					t.Errorf("Create = %v, want non-empty=%v", s.Create, sc.wantCreate[i])
				}
			}
		})
	}
}
