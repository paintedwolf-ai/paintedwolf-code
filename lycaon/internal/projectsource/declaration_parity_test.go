package projectsource

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"unicode/utf16"

	"github.com/lycaon/lycaon/internal/sourcecatalog/declindex"
	"github.com/lycaon/lycaon/internal/testutil"
)

func encodeUTF16BOM(s string, order binary.ByteOrder) []byte {
	var buf bytes.Buffer
	if order == binary.LittleEndian {
		buf.Write([]byte{0xff, 0xfe})
	} else {
		buf.Write([]byte{0xfe, 0xff})
	}
	for _, u := range utf16.Encode([]rune(s)) {
		_ = binary.Write(&buf, order, u)
	}
	return buf.Bytes()
}

// Live declaration reading, a cold index scan, and a warm index query must
// agree on every declaration and every skip reason across encodings, sizes,
// and file classes.
func TestDeclarationParityAcrossEncodingsSizesAndClasses(t *testing.T) {
	root := t.TempDir()
	storeDir := t.TempDir()

	oversizeGo := "package big\n\nfunc HugeUTF8() {}\n" + strings.Repeat("// pad\n", int(declindex.MaxFileBytes/7)+64)
	oversizeUTF16 := encodeUTF16BOM("package big\n\nfunc HugeUTF16() {}\n"+strings.Repeat("// pad\n", int(declindex.MaxFileBytes/14)+64), binary.LittleEndian)
	oversizeBin := append([]byte{0x00, 0x01, 0x02, 0x03}, bytes.Repeat([]byte("A\x00"), int(declindex.MaxFileBytes/2)+64)...)
	oversizeTxt := strings.Repeat("plain text line\n", int(declindex.MaxFileBytes/16)+64)

	fixtures := map[string][]byte{
		"utf8_ok.go":        []byte("package p\n\nfunc LiveUTF8() {}\n"),
		"utf16le_ok.go":     encodeUTF16BOM("package p\n\nfunc LiveUTF16LE() {}\n", binary.LittleEndian),
		"utf16be_ok.go":     encodeUTF16BOM("package p\n\nfunc LiveUTF16BE() {}\n", binary.BigEndian),
		"utf16le_broken.go": encodeUTF16BOM("package p\n\nfunc KeptUTF16() {}\n\nfunc BrokenUTF16(a, = b) {}\n", binary.LittleEndian),
		"binary.go":         []byte("package p\n\x00\x01\x02func NeverBin() {}\n"),
		"latin1.go":         []byte("package p\n// caf\xe9\nfunc Latin1() {}\n"),
		"latin1.txt":        []byte("caf\xe9 notes\n"),
		"huge_utf8.go":      []byte(oversizeGo),
		"huge_utf16le.go":   oversizeUTF16,
		"huge_binary.go":    oversizeBin,
		"huge_plain.txt":    []byte(oversizeTxt),
	}
	names := make([]string, 0, len(fixtures))
	for name, body := range fixtures {
		names = append(names, name)
		testutil.FailErr(t, "write "+name, os.WriteFile(filepath.Join(root, name), body, 0o600))
	}
	slices.Sort(names)

	p := &Project{
		ID: "p1",
		Roots: []Root{{
			ID:        "r1",
			Path:      root,
			IsPrimary: true,
		}},
	}

	type fileAnswer struct {
		decls   []string
		problem string
	}
	live := map[string]fileAnswer{}
	for _, name := range names {
		got := ReadSourceDeclarations(t.Context(), p, "r1", name)
		var decls []string
		for _, sym := range got.Symbols {
			if sym.Kind == SourceSymbolKindHeading || sym.Line < 1 {
				continue
			}
			decls = append(decls, fmt.Sprintf("%s:%s:%d", sym.Kind, sym.Name, sym.Line))
		}
		live[name] = fileAnswer{decls: decls, problem: got.Problem}
	}

	// Spot-check key classes directly so parity cannot pass by agreeing on empty.
	if !slices.Equal(live["utf16le_ok.go"].decls, []string{"function:LiveUTF16LE:3"}) || live["utf16le_ok.go"].problem != "" {
		t.Fatalf("utf16le_ok.go live = %+v", live["utf16le_ok.go"])
	}
	if !slices.Equal(live["utf16be_ok.go"].decls, []string{"function:LiveUTF16BE:3"}) || live["utf16be_ok.go"].problem != "" {
		t.Fatalf("utf16be_ok.go live = %+v", live["utf16be_ok.go"])
	}
	if !slices.Equal(live["utf16le_broken.go"].decls, []string{"function:KeptUTF16:3"}) || live["utf16le_broken.go"].problem == "" {
		t.Fatalf("utf16le_broken.go live = %+v", live["utf16le_broken.go"])
	}
	if len(live["binary.go"].decls) != 0 || live["binary.go"].problem != "" {
		t.Fatalf("binary.go live = %+v, want empty with no problem", live["binary.go"])
	}
	if len(live["latin1.go"].decls) != 0 || live["latin1.go"].problem == "" {
		t.Fatalf("latin1.go live = %+v, want unsupported encoding problem", live["latin1.go"])
	}
	if len(live["latin1.txt"].decls) != 0 || live["latin1.txt"].problem != "" {
		t.Fatalf("latin1.txt live = %+v, want empty with no problem", live["latin1.txt"])
	}
	wantOversized := fmt.Sprintf("larger than %d bytes", declindex.MaxFileBytes)
	for _, huge := range []string{"huge_utf8.go", "huge_utf16le.go"} {
		if len(live[huge].decls) != 0 || live[huge].problem != wantOversized {
			t.Fatalf("%s live = %+v, want problem %q", huge, live[huge], wantOversized)
		}
	}
	for _, ignored := range []string{"huge_binary.go", "huge_plain.txt"} {
		if len(live[ignored].decls) != 0 || live[ignored].problem != "" {
			t.Fatalf("%s live = %+v, want empty with no problem", ignored, live[ignored])
		}
	}

	mgr := declindex.NewManager(declindex.Host{
		DirPath: func() (string, error) { return storeDir, nil },
		StampOf: func(info os.FileInfo) declindex.FileStamp {
			return declindex.FileStamp{Modified: info.ModTime().UnixNano()}
		},
		PathAllowed: func(string, declindex.Scope) bool { return true },
	})
	defer func() { _ = mgr.Drain(t.Context()) }()

	queryIndex := func(phase string) (map[string]fileAnswer, declindex.DeclarationResult) {
		res, err := mgr.Enumerate(t.Context(), "p1:r1", declindex.Query{
			ProjectID: "p1",
			RootID:    "r1",
			RootPath:  root,
			Extractor: DefaultDeclarationExtractor(),
			Limit:     100,
		})
		testutil.FailErr(t, phase+" index query", err)
		out := map[string]fileAnswer{}
		for _, name := range names {
			out[name] = fileAnswer{}
		}
		for _, row := range res.Rows {
			a := out[row.Path]
			a.decls = append(a.decls, fmt.Sprintf("%s:%s:%d", row.Kind, row.Name, row.Line))
			out[row.Path] = a
		}
		for _, fe := range res.Errors {
			a := out[fe.Path]
			a.problem = fe.Error
			out[fe.Path] = a
		}
		return out, res
	}

	cold, coldRes := queryIndex("cold")
	if coldRes.FilesScanned == 0 {
		t.Fatalf("cold scan unexpectedly scanned 0 files: %+v", coldRes)
	}
	warm, warmRes := queryIndex("warm")
	if warmRes.FilesScanned != 0 {
		t.Fatalf("warm query unexpectedly rescanned %d files: %+v", warmRes.FilesScanned, warmRes)
	}
	for _, name := range names {
		if !slices.Equal(cold[name].decls, live[name].decls) || cold[name].problem != live[name].problem {
			t.Errorf("%s: cold=%+v != live=%+v", name, cold[name], live[name])
		}
		if !slices.Equal(warm[name].decls, live[name].decls) || warm[name].problem != live[name].problem {
			t.Errorf("%s: warm=%+v != live=%+v", name, warm[name], live[name])
		}
	}
}

func TestSkippedFilesGapMultiRootAndRemainder(t *testing.T) {
	t.Run("single_root_omits_folder_prefix", func(t *testing.T) {
		gap := SkippedFilesGap(map[DeclarationFileKey]string{
			{RootID: "r1", Path: "b.go"}: "broken",
			{RootID: "r1", Path: "a.go"}: "oversized",
		})
		if gap.Count != 2 || gap.Message != "a.go: oversized\nb.go: broken" {
			t.Fatalf("gap = %+v", gap)
		}
	})

	t.Run("multi_root_preserves_folder", func(t *testing.T) {
		gap := SkippedFilesGap(map[DeclarationFileKey]string{
			{RootID: "app", Path: "main.go"}: "broken",
			{RootID: "lib", Path: "main.go"}: "oversized",
		})
		if gap.Count != 2 || gap.Message != "app/main.go: broken\nlib/main.go: oversized" {
			t.Fatalf("gap = %+v", gap)
		}
	})

	t.Run("remainder_reported_after_20_names", func(t *testing.T) {
		problems := map[DeclarationFileKey]string{}
		for i := range 25 {
			problems[DeclarationFileKey{RootID: "r1", Path: fmt.Sprintf("f%02d.go", i)}] = "broken"
		}
		gap := SkippedFilesGap(problems)
		lines := strings.Split(gap.Message, "\n")
		if gap.Count != 25 || len(lines) != namedSkippedFiles+1 {
			t.Fatalf("count=%d lines=%d message=%q", gap.Count, len(lines), gap.Message)
		}
		if lines[namedSkippedFiles] != "... and 5 more" {
			t.Fatalf("tail line = %q, want %q", lines[namedSkippedFiles], "... and 5 more")
		}
	})
}
