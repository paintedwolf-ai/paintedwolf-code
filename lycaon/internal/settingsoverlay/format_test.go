package settingsoverlay

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

func TestReadFormatMissingIsOne(t *testing.T) {
	root := t.TempDir()
	format, err := ReadFormat(root)
	if err != nil {
		t.Fatalf("ReadFormat: %v", err)
	}
	if format != 1 {
		t.Fatalf("format = %d want 1", format)
	}
	if err := CheckFormat(root); err != nil {
		t.Fatalf("CheckFormat missing: %v", err)
	}
}

// Every way a format file can fail has its own fault, names the file and the
// formats it may declare, and stops the file from being used.
func TestCheckFormatStatesEveryFault(t *testing.T) {
	type fact struct {
		fault   FormatFault
		found   int
		minimum int
		kind    error
	}
	bodies := map[string]fact{
		"overlay_format: [\n":                   {FormatFaultNotYAML, 0, 1, ErrFormatInvalid},
		"overlay_format: 1\n---\nother: true\n": {FormatFaultSeveralDocuments, 0, 1, ErrFormatInvalid},
		"":                                      {FormatFaultMissing, 0, 1, ErrFormatInvalid},
		"other: true\n":                         {FormatFaultMissing, 0, 1, ErrFormatInvalid},
		"- overlay_format\n":                    {FormatFaultMissing, 0, 1, ErrFormatInvalid},
		"overlay_format:\n":                     {FormatFaultMissing, 0, 1, ErrFormatInvalid},
		"overlay_format: three\n":               {FormatFaultNotWholeNumber, 0, 1, ErrFormatInvalid},
		"overlay_format: 0\n":                   {FormatFaultNotPositive, 0, 1, ErrFormatInvalid},
		"overlay_format: 1\n":                   {FormatFaultTooOldForArtifact, 1, formatMinimums[BasenameIgnores], ErrFormatInvalid},
		fmt.Sprintf("overlay_format: %d\n", MaxFormat+1): {FormatFaultTooNew, MaxFormat + 1, 1, ErrFormatTooNew},
	}
	seen := map[FormatFault]bool{}
	check := func(root string, want fact) {
		t.Helper()
		err := CheckFormat(root)
		var got *FormatError
		if !errors.As(err, &got) || !errors.Is(err, want.kind) {
			t.Fatalf("%s: %v, want a format error of kind %v", want.fault, err, want.kind)
		}
		if got.Path != FormatPath(root) || (fact{got.Fault, got.Found, got.Minimum, want.kind}) != want {
			t.Errorf("format error = %+v, want %+v for %s", got, want, FormatPath(root))
		}
		seen[got.Fault] = true
	}
	for body, want := range bodies {
		root := t.TempDir()
		writeFormat(t, root, body)
		if want.fault == FormatFaultTooOldForArtifact {
			testutil.FailErr(t, "write ignores", os.WriteFile(filepath.Join(Dir(root), BasenameIgnores), []byte("version: 1\n"), 0o600))
		}
		check(root, want)
	}
	unreadable := t.TempDir()
	testutil.FailErr(t, "put a folder in the file's place", os.MkdirAll(FormatPath(unreadable), 0o700))
	check(unreadable, fact{FormatFaultUnreadable, 0, 1, ErrFormatUnreadable})
	if err := EnsureCurrentFormat(unreadable); !errors.Is(err, ErrFormatUnreadable) {
		t.Errorf("raising the format = %v, want the unreadable file refused", err)
	}
	missingFile := t.TempDir()
	testutil.FailErr(t, "mkdir overlay", os.MkdirAll(Dir(missingFile), 0o700))
	testutil.FailErr(t, "write ignores", os.WriteFile(filepath.Join(Dir(missingFile), BasenameIgnores), []byte("version: 1\n"), 0o600))
	check(missingFile, fact{FormatFaultFileMissing, 0, formatMinimums[BasenameIgnores], ErrFormatInvalid})
	for _, fault := range FormatFaults() {
		if !seen[fault] {
			t.Errorf("no file produces fault %s", fault)
		}
	}
}

// The minimum format comes from the project's files for every fault; when the
// project's overlay directory cannot be inspected, no minimum is claimed.
func TestCheckFormatMatrixMinimumFromProjectFiles(t *testing.T) {
	for _, withIgnores := range []bool{false, true} {
		wantMin := 1
		if withIgnores {
			wantMin = formatMinimums[BasenameIgnores]
		}
		for _, tc := range []struct {
			name    string
			present bool
			body    string
			fault   FormatFault
		}{
			{"missing", false, "", FormatFaultFileMissing},
			{"empty", true, "", FormatFaultMissing},
			{"malformed", true, "overlay_format: [\n", FormatFaultNotYAML},
			{"too_low", true, "overlay_format: 1\n", FormatFaultTooOldForArtifact},
			{"right", true, fmt.Sprintf("overlay_format: %d\n", MaxFormat), ""},
		} {
			root := t.TempDir()
			if withIgnores {
				testutil.FailErr(t, "mkdir overlay", os.MkdirAll(Dir(root), 0o700))
				testutil.FailErr(t, "write ignores", os.WriteFile(filepath.Join(Dir(root), BasenameIgnores), []byte("version: 1\n"), 0o600))
			}
			if tc.present {
				writeFormat(t, root, tc.body)
			}
			err := CheckFormat(root)
			wantOK := tc.fault == "" || (!withIgnores && (tc.fault == FormatFaultFileMissing || tc.fault == FormatFaultTooOldForArtifact))
			if wantOK {
				if err != nil {
					t.Errorf("%s (ignores=%v): unexpected err %v", tc.name, withIgnores, err)
				}
				continue
			}
			var got *FormatError
			if !errors.As(err, &got) {
				t.Fatalf("%s (ignores=%v): err = %v, want *FormatError", tc.name, withIgnores, err)
			}
			if got.Fault != tc.fault || got.Minimum != wantMin {
				t.Errorf("%s (ignores=%v): got fault=%s min=%d, want fault=%s min=%d", tc.name, withIgnores, got.Fault, got.Minimum, tc.fault, wantMin)
			}
			// Carrying out the suggested step makes CheckFormat pass.
			if tc.fault == FormatFaultFileMissing {
				testutil.FailErr(t, "create missing overlay.yaml", EnsureCurrentFormat(root))
			} else {
				writeFormat(t, root, fmt.Sprintf("overlay_format: %d\n", got.Minimum))
			}
			if err := CheckFormat(root); err != nil {
				t.Errorf("%s (ignores=%v): CheckFormat after repair = %v", tc.name, withIgnores, err)
			}
		}
	}

	// Uninspectable overlay directory: claim no minimum (Minimum == 0).
	blocked := t.TempDir()
	testutil.FailErr(t, "put regular file at .paintedwolf", os.WriteFile(Dir(blocked), []byte("not a dir"), 0o600))
	var got *FormatError
	if err := CheckFormat(blocked); !errors.As(err, &got) || got.Minimum != 0 {
		t.Fatalf("uninspectable overlay dir: err = %v (got %+v), want *FormatError with Minimum=0", err, got)
	}
	if _, hasMin := got.NoticeContext()["minimum"]; hasMin {
		t.Fatalf("NoticeContext claimed minimum when files could not be inspected: %+v", got.NoticeContext())
	}
}

// CreateCurrentFormat creates a missing overlay.yaml and never modifies an
// existing one (returning its present state instead).
func TestCreateCurrentFormatNeverModifiesExistingFile(t *testing.T) {
	// Missing + ignores -> creates overlay_format: 3.
	missing := t.TempDir()
	testutil.FailErr(t, "mkdir overlay", os.MkdirAll(Dir(missing), 0o700))
	testutil.FailErr(t, "write ignores", os.WriteFile(filepath.Join(Dir(missing), BasenameIgnores), []byte("version: 1\n"), 0o600))
	testutil.FailErr(t, "CreateCurrentFormat missing", CreateCurrentFormat(missing))
	if err := CheckFormat(missing); err != nil {
		t.Fatalf("CheckFormat after create = %v", err)
	}

	// Existing v2 + ignores -> bytes stay v2, returns FormatFaultTooOldForArtifact.
	existing := t.TempDir()
	writeFormat(t, existing, "overlay_format: 2\n")
	testutil.FailErr(t, "write ignores", os.WriteFile(filepath.Join(Dir(existing), BasenameIgnores), []byte("version: 1\n"), 0o600))
	var got *FormatError
	if err := CreateCurrentFormat(existing); !errors.As(err, &got) || got.Fault != FormatFaultTooOldForArtifact || got.Found != 2 {
		t.Fatalf("CreateCurrentFormat on v2 = %v, want too_old_for_artifact(found=2)", err)
	}
	raw, err := os.ReadFile(FormatPath(existing))
	testutil.FailErr(t, "read existing overlay.yaml", err)
	if string(raw) != "overlay_format: 2\n" {
		t.Fatalf("existing overlay.yaml was modified to %q", raw)
	}

	// File appears after the initial existence check and right before rename:
	// NoReplace preserves the concurrent file's bytes and returns its state.
	raced := t.TempDir()
	testutil.FailErr(t, "mkdir raced overlay", os.MkdirAll(Dir(raced), 0o700))
	testutil.FailErr(t, "write raced ignores", os.WriteFile(filepath.Join(Dir(raced), BasenameIgnores), []byte("version: 1\n"), 0o600))
	prevHook := testHookBeforeCreateCommit
	testHookBeforeCreateCommit = func() error {
		return os.WriteFile(FormatPath(raced), []byte("overlay_format: 2\n"), 0o600)
	}
	t.Cleanup(func() { testHookBeforeCreateCommit = prevHook })
	var racedErr *FormatError
	if err := CreateCurrentFormat(raced); !errors.As(err, &racedErr) || racedErr.Fault != FormatFaultTooOldForArtifact || racedErr.Found != 2 {
		t.Fatalf("CreateCurrentFormat raced = %v, want too_old_for_artifact(found=2)", err)
	}
	racedBytes, err := os.ReadFile(FormatPath(raced))
	testutil.FailErr(t, "read raced overlay.yaml", err)
	if string(racedBytes) != "overlay_format: 2\n" {
		t.Fatalf("raced overlay.yaml was clobbered to %q", racedBytes)
	}
}

func TestBrokenSymlinkFormatFile(t *testing.T) {
	// 1. Broken symlink is reported as FormatFaultBrokenLink (naming link & target)
	//    and left untouched by CheckFormat, CreateCurrentFormat, and EnsureCurrentFormat.
	root := t.TempDir()
	testutil.FailErr(t, "mkdir overlay", os.MkdirAll(Dir(root), 0o700))
	linkPath := FormatPath(root)
	missingTarget := filepath.Join(Dir(root), "missing-target.yaml")
	testutil.FailErr(t, "create broken symlink", os.Symlink(missingTarget, linkPath))

	assertBroken := func(op string, err error) {
		t.Helper()
		var fe *FormatError
		if !errors.As(err, &fe) || fe.Fault != FormatFaultBrokenLink || fe.Path != linkPath || fe.Target != missingTarget {
			t.Fatalf("%s = %v, want FormatFaultBrokenLink path=%q target=%q", op, err, linkPath, missingTarget)
		}
		info, lstatErr := os.Lstat(linkPath)
		if lstatErr != nil || info.Mode()&os.ModeSymlink == 0 {
			t.Fatalf("%s replaced broken symlink: lstat=%v mode=%v", op, lstatErr, info)
		}
		gotTarget, readlinkErr := os.Readlink(linkPath)
		if readlinkErr != nil || gotTarget != missingTarget {
			t.Fatalf("%s changed symlink target to %q (err=%v)", op, gotTarget, readlinkErr)
		}
		ctx := fe.NoticeContext()
		if ctx["fault"] != string(FormatFaultBrokenLink) || ctx["target"] != missingTarget || ctx["path"] != linkPath {
			t.Fatalf("%s notice context = %+v", op, ctx)
		}
	}

	assertBroken("CheckFormat", CheckFormat(root))
	assertBroken("CreateCurrentFormat", CreateCurrentFormat(root))
	assertBroken("EnsureCurrentFormat", EnsureCurrentFormat(root))

	// 2. Broken symlink appearing between check and rename in CreateCurrentFormat.
	raced := t.TempDir()
	testutil.FailErr(t, "mkdir raced overlay", os.MkdirAll(Dir(raced), 0o700))
	racedLink := FormatPath(raced)
	racedTarget := filepath.Join(Dir(raced), "nowhere.yaml")
	prevHook := testHookBeforeCreateCommit
	testHookBeforeCreateCommit = func() error {
		return os.Symlink(racedTarget, racedLink)
	}
	t.Cleanup(func() { testHookBeforeCreateCommit = prevHook })
	var racedErr *FormatError
	if err := CreateCurrentFormat(raced); !errors.As(err, &racedErr) || racedErr.Fault != FormatFaultBrokenLink || racedErr.Target != racedTarget {
		t.Fatalf("CreateCurrentFormat raced broken link = %v, want broken_link -> %s", err, racedTarget)
	}
	if gotTarget, err := os.Readlink(racedLink); err != nil || gotTarget != racedTarget {
		t.Fatalf("raced broken link was modified: target=%q err=%v", gotTarget, err)
	}

	// 3. Good symlink still works normally.
	good := t.TempDir()
	testutil.FailErr(t, "mkdir good overlay", os.MkdirAll(Dir(good), 0o700))
	realTarget := filepath.Join(Dir(good), "real-overlay.yaml")
	testutil.FailErr(t, "write target", os.WriteFile(realTarget, []byte("overlay_format: 3\n"), 0o600))
	testutil.FailErr(t, "symlink to real target", os.Symlink(realTarget, FormatPath(good)))
	testutil.FailErr(t, "CheckFormat good symlink", CheckFormat(good))
}

func TestParseFormatRejectsNonWholeScalars(t *testing.T) {
	cases := []struct {
		name  string
		value string
	}{
		{"fraction", "3.5"},
		{"float_zero_fraction", "3.0"},
		{"scientific", "3e0"},
		{"quoted_int", `"3"`},
		{"word", "three"},
		{"fraction_above_max", fmt.Sprintf("%d.1", MaxFormat)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			testutil.FailErr(t, "mkdir overlay", os.MkdirAll(Dir(root), 0o700))
			testutil.FailErr(t, "write overlay.yaml", os.WriteFile(FormatPath(root), []byte("overlay_format: "+tc.value+"\n"), 0o600))
			var fe *FormatError
			if err := CheckFormat(root); !errors.As(err, &fe) || fe.Fault != FormatFaultNotWholeNumber {
				t.Fatalf("overlay_format: %s -> %v, want FormatFaultNotWholeNumber", tc.value, err)
			}
		})
	}
}

func TestFormatPath(t *testing.T) {
	root := t.TempDir()
	want := filepath.Join(root, DirName(), FormatFileName)
	if got := FormatPath(root); got != want {
		t.Fatalf("FormatPath = %q want %q", got, want)
	}
	if FormatPath("") != "" {
		t.Fatal("empty root")
	}
}

func writeFormat(t *testing.T, root, body string) {
	t.Helper()
	dir := Dir(root)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatalf("mkdir overlay: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, FormatFileName), []byte(body), 0o600); err != nil {
		t.Fatalf("write overlay format: %v", err)
	}
}
