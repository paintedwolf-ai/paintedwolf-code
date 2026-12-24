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
	for _, fault := range FormatFaults() {
		if !seen[fault] {
			t.Errorf("no file produces fault %s", fault)
		}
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
