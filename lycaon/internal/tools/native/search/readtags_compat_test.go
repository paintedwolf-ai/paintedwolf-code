package search

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/sourcebranch"
	"github.com/lycaon/lycaon/internal/sourcecatalog"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
)

type dirtyOverlayDocs struct {
	*draftTestDocuments
	dirty []tools.EditorDocumentPath
}

func (d *dirtyOverlayDocs) DirtyDocuments(_ context.Context, _ string, _ sourcebranch.ID) ([]tools.EditorDocumentPath, error) {
	return d.dirty, nil
}

func TestReadtagsActionsDifferential(t *testing.T) {
	oracle := requireReadtagsOracleIfEnabled(t)
	h := newHarness(t, map[string]string{
		"tags": strings.Join([]string{
			"!_TAG_FILE_FORMAT\t2\t/extended/",
			"!_TAG_FILE_SORTED\t1\t/sorted/",
			"-dash\td.go\t5;\"\tkind:v",
			"Alpha\ta.go\t10;\"\tkind:f",
			"Beta\tb.go\t20;\"\tkind:v",
		}, "\n") + "\n",
	})

	cases := []struct {
		name         string
		args         []string
		wantCode     int
		wantOut      string
		wantStderr   bool
		skipArgvFail bool // -- is rejected by commandprogram argv binder before runReadtags
	}{
		{name: "distinct names last wins A then B", args: []string{"Alpha", "Beta"}, wantCode: 0, wantOut: "Beta\tb.go\t20\n"},
		{name: "distinct names last wins B then A", args: []string{"Beta", "Alpha"}, wantCode: 0, wantOut: "Alpha\ta.go\t10\n"},
		{name: "option after name -e", args: []string{"Alpha", "-e"}, wantCode: 0, wantOut: "Alpha\ta.go\t10;\"\tkind:f\n"},
		{name: "option after name -p", args: []string{"Al", "-p"}, wantCode: 0, wantOut: "Alpha\ta.go\t10\n"},
		{name: "conflict -l before name", args: []string{"-l", "Alpha"}, wantCode: 1, wantOut: "", wantStderr: true},
		{name: "conflict name before -l", args: []string{"Alpha", "-l"}, wantCode: 1, wantOut: "", wantStderr: true},
		{name: "conflict -P -l name has no partial stdout", args: []string{"-P", "-l", "Alpha"}, wantCode: 1, wantOut: "", wantStderr: true},
		{name: "conflict -P name -l has no partial stdout", args: []string{"-P", "Alpha", "-l"}, wantCode: 1, wantOut: "", wantStderr: true},
		{name: "conflict -D -l name has no partial stdout", args: []string{"-D", "-l", "Alpha"}, wantCode: 1, wantOut: "", wantStderr: true},
		{name: "conflict -l - name", args: []string{"-l", "-", "Alpha"}, wantCode: 1, wantOut: "", wantStderr: true},
		{name: "-D -l lists pseudo then regular", args: []string{"-D", "-l"}, wantCode: 0, wantOut: "!_TAG_FILE_FORMAT\t2\t/extended/\n!_TAG_FILE_SORTED\t1\t/sorted/\n-dash\td.go\t5\nAlpha\ta.go\t10\nBeta\tb.go\t20\n"},
		{name: "-l -D lists pseudo then regular", args: []string{"-l", "-D"}, wantCode: 0, wantOut: "!_TAG_FILE_FORMAT\t2\t/extended/\n!_TAG_FILE_SORTED\t1\t/sorted/\n-dash\td.go\t5\nAlpha\ta.go\t10\nBeta\tb.go\t20\n"},
		{name: "-D with name lists pseudo then match", args: []string{"-D", "Alpha"}, wantCode: 0, wantOut: "!_TAG_FILE_FORMAT\t2\t/extended/\n!_TAG_FILE_SORTED\t1\t/sorted/\nAlpha\ta.go\t10\n"},
		{name: "name then -D lists pseudo then match", args: []string{"Alpha", "-D"}, wantCode: 0, wantOut: "!_TAG_FILE_FORMAT\t2\t/extended/\n!_TAG_FILE_SORTED\t1\t/sorted/\nAlpha\ta.go\t10\n"},
		{name: "-P alone lists pseudo tags", args: []string{"-P"}, wantCode: 0, wantOut: "!_TAG_FILE_FORMAT\t2\t/extended/\n!_TAG_FILE_SORTED\t1\t/sorted/\n"},
		{name: "-P -D lists pseudo once", args: []string{"-P", "-D"}, wantCode: 0, wantOut: "!_TAG_FILE_FORMAT\t2\t/extended/\n!_TAG_FILE_SORTED\t1\t/sorted/\n"},
		{name: "-D -P lists pseudo once", args: []string{"-D", "-P"}, wantCode: 0, wantOut: "!_TAG_FILE_FORMAT\t2\t/extended/\n!_TAG_FILE_SORTED\t1\t/sorted/\n"},
		{name: "dash separator before dash-leading name", args: []string{"-", "-dash"}, wantCode: 0, wantOut: "-dash\td.go\t5\n"},
		{name: "dash separator with multiple names last wins", args: []string{"-", "Alpha", "Beta"}, wantCode: 0, wantOut: "Beta\tb.go\t20\n"},
		{name: "dash separator alone has no action", args: []string{"-"}, wantCode: 1, wantOut: "", wantStderr: true},
		{name: "double-dash rejected as unknown option", args: []string{"--", "-dash"}, wantCode: 1, wantOut: "", wantStderr: true, skipArgvFail: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			argv := append([]string{"readtags"}, tc.args...)
			r := h.exec("", argv...)
			if tc.skipArgvFail {
				if r.err == nil && r.result.Status == 0 {
					t.Fatalf("expected failure for %v, got status=0 out=%q", tc.args, r.stdout)
				}
				if r.stdout != "" {
					t.Fatalf("expected empty stdout on invalid action %v, got %q", tc.args, r.stdout)
				}
				if oracle != "" {
					oOut, _, oCode := runOracleReadtags(t, h.root, "", tc.args...)
					if oCode == 0 || oOut != "" {
						t.Fatalf("oracle unexpectedly accepted %v: rc=%d out=%q", tc.args, oCode, oOut)
					}
				}
				return
			}
			if r.err != nil {
				t.Fatalf("unexpected err: %v (stderr=%q)", r.err, r.stderr)
			}
			if r.result.Status != tc.wantCode {
				t.Fatalf("status=%d want=%d stderr=%q", r.result.Status, tc.wantCode, r.stderr)
			}
			if r.stdout != tc.wantOut {
				t.Fatalf("stdout=%q want=%q", r.stdout, tc.wantOut)
			}
			if tc.wantStderr && strings.TrimSpace(r.stderr) == "" {
				t.Fatalf("expected diagnostic on stderr for %v", tc.args)
			}
			if oracle != "" {
				oOut, oErr, oCode := runOracleReadtags(t, h.root, "", tc.args...)
				if oCode != r.result.Status || oOut != r.stdout {
					t.Fatalf("oracle mismatch for %v:\nnative: rc=%d out=%q err=%q\noracle: rc=%d out=%q err=%q",
						tc.args, r.result.Status, r.stdout, r.stderr, oCode, oOut, oErr)
				}
				if tc.wantStderr && strings.TrimSpace(oErr) == "" {
					t.Fatalf("oracle unexpectedly had empty stderr for %v", tc.args)
				}
			}
		})
	}
}

func TestReadtagsCaseSemanticsCLocaleDifferential(t *testing.T) {
	oracle := requireReadtagsOracleIfEnabled(t)
	unsorted := strings.Join([]string{
		"!_TAG_FILE_FORMAT\t2\t//",
		"!_TAG_FILE_SORTED\t0\t//",
		"Alpha\ta.go\t1",
		"alpha\ta2.go\t2",
		"Caf\xc3\xa9\tc1.go\t3",
		"caf\xc3\xa9\tc2.go\t4",
		"Caf\xc3\x89\tc3.go\t5",
		"\xc3\x89clair\te1.go\t6",
		"\xc3\xa9clair\te2.go\t7",
		"\xfffoo\tx1.go\t8",
		"\xffFoo\tx2.go\t9",
	}, "\n") + "\n"
	// Sorted by raw bytes (!TAG_FILE_SORTED=1).
	sorted1 := strings.Join([]string{
		"!_TAG_FILE_FORMAT\t2\t//",
		"!_TAG_FILE_SORTED\t1\t//",
		"Alpha\ta.go\t1",
		"Caf\xc3\x89\tc3.go\t5",
		"Caf\xc3\xa9\tc1.go\t3",
		"alpha\ta2.go\t2",
		"caf\xc3\xa9\tc2.go\t4",
		"\xc3\x89clair\te1.go\t6",
		"\xc3\xa9clair\te2.go\t7",
		"\xffFoo\tx2.go\t9",
		"\xfffoo\tx1.go\t8",
	}, "\n") + "\n"
	// Fold-sorted by ASCII toupper (!_TAG_FILE_SORTED=2).
	sorted2 := strings.Join([]string{
		"!_TAG_FILE_FORMAT\t2\t//",
		"!_TAG_FILE_SORTED\t2\t//",
		"Alpha\ta.go\t1",
		"alpha\ta2.go\t2",
		"Caf\xc3\x89\tc3.go\t5",
		"Caf\xc3\xa9\tc1.go\t3",
		"caf\xc3\xa9\tc2.go\t4",
		"\xc3\x89clair\te1.go\t6",
		"\xc3\xa9clair\te2.go\t7",
		"\xfffoo\tx1.go\t8",
		"\xffFoo\tx2.go\t9",
	}, "\n") + "\n"

	h := newHarness(t, map[string]string{
		"case0.tags": unsorted,
		"case1.tags": sorted1,
		"case2.tags": sorted2,
	})

	queries := []struct {
		name  string
		extra []string
		want0 string
		want1 string
		want2 string
	}{
		{
			name:  "icase exact cafe matches ASCII C/c only, not accented E",
			extra: []string{"-i", "caf\xc3\xa9"},
			want0: "Caf\xc3\xa9\tc1.go\t3\ncaf\xc3\xa9\tc2.go\t4\n",
			want1: "Caf\xc3\xa9\tc1.go\t3\ncaf\xc3\xa9\tc2.go\t4\n",
			want2: "Caf\xc3\xa9\tc1.go\t3\ncaf\xc3\xa9\tc2.go\t4\n",
		},
		{
			name:  "icase exact CafE uppercase acute does not match lowercase acute",
			extra: []string{"-i", "Caf\xc3\x89"},
			want0: "Caf\xc3\x89\tc3.go\t5\n",
			want1: "Caf\xc3\x89\tc3.go\t5\n",
			want2: "Caf\xc3\x89\tc3.go\t5\n",
		},
		{
			name:  "icase exact eclair does not fold non-ASCII E-acute",
			extra: []string{"-i", "\xc3\xa9clair"},
			want0: "\xc3\xa9clair\te2.go\t7\n",
			want1: "\xc3\xa9clair\te2.go\t7\n",
			want2: "\xc3\xa9clair\te2.go\t7\n",
		},
		{
			name:  "icase prefix e-acute does not fold non-ASCII E-acute",
			extra: []string{"-i", "-p", "\xc3\xa9"},
			want0: "\xc3\xa9clair\te2.go\t7\n",
			want1: "\xc3\xa9clair\te2.go\t7\n",
			want2: "\xc3\xa9clair\te2.go\t7\n",
		},
		{
			name:  "icase exact invalid UTF-8 folds ASCII tail bytes only",
			extra: []string{"-i", "\xffFOO"},
			want0: "\xfffoo\tx1.go\t8\n\xffFoo\tx2.go\t9\n",
			want1: "\xffFoo\tx2.go\t9\n\xfffoo\tx1.go\t8\n",
			want2: "\xfffoo\tx1.go\t8\n\xffFoo\tx2.go\t9\n",
		},
		{
			name:  "icase prefix invalid UTF-8 folds ASCII tail bytes only",
			extra: []string{"-i", "-p", "\xffF"},
			want0: "\xfffoo\tx1.go\t8\n\xffFoo\tx2.go\t9\n",
			want1: "\xffFoo\tx2.go\t9\n\xfffoo\tx1.go\t8\n",
			want2: "\xfffoo\tx1.go\t8\n\xffFoo\tx2.go\t9\n",
		},
	}

	files := []struct {
		file string
		pick func(q int) string
	}{
		{"case0.tags", func(q int) string { return queries[q].want0 }},
		{"case1.tags", func(q int) string { return queries[q].want1 }},
		{"case2.tags", func(q int) string { return queries[q].want2 }},
	}

	for _, f := range files {
		for qi, q := range queries {
			t.Run(f.file+"/"+q.name, func(t *testing.T) {
				args := append([]string{"-t", f.file}, q.extra...)
				r := h.exec("", append([]string{"readtags"}, args...)...)
				if r.err != nil || r.result.Status != 0 {
					t.Fatalf("unexpected failure: status=%d err=%v stderr=%q", r.result.Status, r.err, r.stderr)
				}
				want := f.pick(qi)
				if r.stdout != want {
					t.Fatalf("stdout=%q want=%q", r.stdout, want)
				}
				if oracle != "" {
					oOut, oErr, oCode := runOracleReadtags(t, h.root, "", args...)
					if oCode != r.result.Status || oOut != r.stdout {
						t.Fatalf("oracle mismatch for %v:\nnative: rc=%d out=%q\noracle: rc=%d out=%q err=%q",
							args, r.result.Status, r.stdout, oCode, oOut, oErr)
					}
				}
			})
		}
	}
}

func TestReadtagsProjectTagsCaseResidualColdWarmAndOverlay(t *testing.T) {
	oracle := requireReadtagsOracleIfEnabled(t)
	h := newHarness(t, map[string]string{
		"main.go": "package main\nfunc Café() {}\nfunc café() {}\nfunc CafÉ() {}\nfunc Éclair() {}\nfunc éclair() {}\n",
	})
	cfgDir := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", cfgDir)
	t.Setenv("HOME", cfgDir)
	cat := sourcecatalog.New()
	t.Cleanup(func() { _ = cat.Drain(context.Background()) })
	h.owners.Catalog = cat

	// Verify generated pseudo-tags are in sorted order (!TAG_PROC_CWD before !_TAG_PROGRAM_NAME).
	rPseudo := h.exec("", "readtags", "--project-tags", "-D")
	if rPseudo.err != nil || rPseudo.result.Status != 0 {
		t.Fatalf("--project-tags -D failed: status=%d err=%v stderr=%q", rPseudo.result.Status, rPseudo.err, rPseudo.stderr)
	}
	cwdIdx := strings.Index(rPseudo.stdout, "!_TAG_PROC_CWD\t")
	progIdx := strings.Index(rPseudo.stdout, "!_TAG_PROGRAM_NAME\t")
	if cwdIdx < 0 || progIdx < 0 || cwdIdx >= progIdx {
		t.Fatalf("generated pseudo-tags not sorted (!TAG_PROC_CWD before !_TAG_PROGRAM_NAME):\n%s", rPseudo.stdout)
	}

	// Materialize generated tags for oracle + concrete comparison.
	rAll := h.exec("", "readtags", "--project-tags", "-P", "-ne", "-l")
	if rAll.err != nil || rAll.result.Status != 0 {
		t.Fatalf("materialize --project-tags failed: status=%d err=%v stderr=%q", rAll.result.Status, rAll.err, rAll.stderr)
	}
	matPath := filepath.Join(h.root, "materialized.tags")
	testutil.FailErr(t, "write materialized tags", os.WriteFile(matPath, []byte(rAll.stdout), 0o600))

	checkQueries := func(stage string, matFile string) {
		t.Helper()
		qs := [][]string{
			{"-i", "-ne", "caf\xc3\xa9"},
			{"-i", "-ne", "Caf\xc3\x89"},
			{"-i", "-ne", "\xc3\xa9clair"},
			{"-i", "-p", "-ne", "\xc3\xa9"},
			// Truncated invalid UTF-8 prefix must still match Éclair (\xc3\x89...) and éclair (\xc3\xa9...).
			{"-i", "-p", "-ne", "\xc3"},
		}
		for _, q := range qs {
			gen := h.exec("", append([]string{"readtags", "--project-tags"}, q...)...)
			mat := h.exec("", append([]string{"readtags", "-t", matFile}, q...)...)
			if gen.err != nil || mat.err != nil {
				t.Fatalf("%s %v err: gen=%v mat=%v", stage, q, gen.err, mat.err)
			}
			if gen.stdout != mat.stdout || gen.result.Status != mat.result.Status {
				t.Fatalf("%s %v mismatch:\ngen=%q (rc=%d)\nmat=%q (rc=%d)", stage, q, gen.stdout, gen.result.Status, mat.stdout, mat.result.Status)
			}
			if oracle != "" {
				oOut, oErr, oCode := runOracleReadtags(t, h.root, "", append([]string{"-t", matFile}, q...)...)
				if oCode != gen.result.Status || oOut != gen.stdout {
					t.Fatalf("%s %v oracle mismatch:\ngen=%q (rc=%d)\noracle=%q (rc=%d err=%q)", stage, q, gen.stdout, gen.result.Status, oOut, oCode, oErr)
				}
			}
		}
	}

	// Cold / first query pass, then warm indexed pass.
	checkQueries("cold", "materialized.tags")
	checkQueries("warm", "materialized.tags")

	// Session draft overlay with additional accented declarations.
	h.tc.Source.EditorDocuments = &dirtyOverlayDocs{
		draftTestDocuments: &draftTestDocuments{},
		dirty: []tools.EditorDocumentPath{{
			RootID: h.tc.Source.ActiveRootID,
			Path:   "main.go",
			Text:   "package main\nfunc Café() {}\nfunc café() {}\nfunc CafÉ() {}\nfunc Éclair() {}\nfunc éclair() {}\nfunc CafÉDraft() {}\n",
		}},
	}
	rOverlayAll := h.exec("", "readtags", "--project-tags", "-P", "-ne", "-l")
	if rOverlayAll.err != nil || rOverlayAll.result.Status != 0 {
		t.Fatalf("materialize overlay --project-tags failed: status=%d err=%v stderr=%q", rOverlayAll.result.Status, rOverlayAll.err, rOverlayAll.stderr)
	}
	matOverlayPath := filepath.Join(h.root, "materialized-overlay.tags")
	testutil.FailErr(t, "write materialized overlay tags", os.WriteFile(matOverlayPath, []byte(rOverlayAll.stdout), 0o600))
	checkQueries("overlay", "materialized-overlay.tags")
}

func TestReadtagsEscapingFormatsAndMalformedDifferential(t *testing.T) {
	oracle := requireReadtagsOracleIfEnabled(t)
	bodyWithExt := "a\\tb\tdir\\\\sub\\tf.go\t/^line\\twith\\\\slash$/;\"\tkind:f\tval:x\\ty\\\\z\\q\\x41\\\n"
	bodyNoExt := "a\\tb\tdir\\\\sub\\tf.go\t/^pat\\t\\\\$/\n"
	fileCtrl := "Foo\ta\x01b\\\\c\t1\n"
	fileEscaped := "Foo\ta\\x01b\\\\c\\td\t1\n"
	ptEsc := "!_TAG_FILE_FORMAT\t2\t//\n!_TAG_PROC_CWD\t/tmp/a\\\\b\\tc/\t//\nFoo\ta.go\t1\n"
	sortedEsc := "!_TAG_FILE_FORMAT\t2\t//\n!_TAG_FILE_SORTED\t1\t//\nab\tf2.go\t2\naz\tf3.go\t3\na\\x7fb\tf1.go\t1\n"
	malformedMix := "!_TAG_FILE_FORMAT\t2\t//\nFirst\ta.go\t1\nnotab\none\ttab\n\temptyname.go\t2\nEmptyEx\tb.go\t\nEmptyFile\t\t3\nLast\tc.go\t4\n"

	h := newHarness(t, map[string]string{
		"fmt1.tags":          "!_TAG_FILE_FORMAT\t1\t//\n" + bodyWithExt,
		"fmt2.tags":          "!_TAG_FILE_FORMAT\t2\t//\n" + bodyWithExt,
		"nohdr.tags":         bodyWithExt,
		"uctags_only.tags":   "!_TAG_FILE_FORMAT\t2\t//\n!_TAG_OUTPUT_MODE\tu-ctags\t//\n" + bodyWithExt,
		"slash_only.tags":    "!_TAG_FILE_FORMAT\t2\t//\n!_TAG_OUTPUT_FILESEP\tslash\t//\n" + bodyWithExt,
		"uctags_slash.tags":  "!_TAG_FILE_FORMAT\t2\t//\n!_TAG_OUTPUT_MODE\tu-ctags\t//\n!_TAG_OUTPUT_FILESEP\tslash\t//\n" + bodyWithExt,
		"fmt1_us.tags":       "!_TAG_FILE_FORMAT\t1\t//\n!_TAG_OUTPUT_MODE\tu-ctags\t//\n!_TAG_OUTPUT_FILESEP\tslash\t//\n" + bodyWithExt,
		"ectags_slash.tags":  "!_TAG_FILE_FORMAT\t2\t//\n!_TAG_OUTPUT_MODE\te-ctags\t//\n!_TAG_OUTPUT_FILESEP\tslash\t//\n" + bodyWithExt,
		"uctags_bs.tags":     "!_TAG_FILE_FORMAT\t2\t//\n!_TAG_OUTPUT_MODE\tu-ctags\t//\n!_TAG_OUTPUT_FILESEP\tbackslash\t//\n" + bodyWithExt,
		"fmt1_noext.tags":    "!_TAG_FILE_FORMAT\t1\t//\n" + bodyNoExt,
		"fmt2_noext.tags":    "!_TAG_FILE_FORMAT\t2\t//\n" + bodyNoExt,
		"ctrl_raw.tags":      "!_TAG_FILE_FORMAT\t2\t//\n" + fileCtrl,
		"ctrl_us.tags":       "!_TAG_OUTPUT_MODE\tu-ctags\t//\n!_TAG_OUTPUT_FILESEP\tslash\t//\n" + fileEscaped,
		"pseudo_esc.tags":    ptEsc,
		"sorted_esc.tags":    sortedEsc,
		"malformed_mix.tags": malformedMix,
	})

	rawFileOut := "a\tb\tdir\\\\sub\\tf.go\t/^line\\twith\\\\slash$/;\"\tkind:f\tval:x\ty\\z\\qA\\\n"
	rawFileEscOut := "a\\tb\tdir\\\\sub\\tf.go\t/^line\\twith\\\\slash$/;\"\tkind:f\tval:x\\ty\\\\z\\\\qA\\\\\n"
	decFileOut := "a\tb\tdir\\sub\tf.go\t/^line\\twith\\\\slash$/;\"\tkind:f\tval:x\ty\\z\\qA\\\n"
	decFileEscOut := "a\\tb\tdir\\\\sub\\tf.go\t/^line\\twith\\\\slash$/;\"\tkind:f\tval:x\\ty\\\\z\\\\qA\\\\\n"

	cases := []struct {
		name    string
		args    []string
		wantOut string
	}{
		{"fmt1 raw", []string{"-t", "fmt1.tags", "-e", "-l"}, rawFileOut},
		{"fmt1 -E", []string{"-t", "fmt1.tags", "-e", "-E", "-l"}, rawFileEscOut},
		{"fmt2 raw", []string{"-t", "fmt2.tags", "-e", "-l"}, rawFileOut},
		{"fmt2 -E", []string{"-t", "fmt2.tags", "-e", "-E", "-l"}, rawFileEscOut},
		{"nohdr raw", []string{"-t", "nohdr.tags", "-e", "-l"}, rawFileOut},
		{"nohdr -E", []string{"-t", "nohdr.tags", "-e", "-E", "-l"}, rawFileEscOut},
		{"uctags only keeps file raw", []string{"-t", "uctags_only.tags", "-e", "-l"}, rawFileOut},
		{"slash only keeps file raw", []string{"-t", "slash_only.tags", "-e", "-l"}, rawFileOut},
		{"uctags+slash decodes file", []string{"-t", "uctags_slash.tags", "-e", "-l"}, decFileOut},
		{"uctags+slash -E re-escapes file", []string{"-t", "uctags_slash.tags", "-e", "-E", "-l"}, decFileEscOut},
		{"fmt1+uctags+slash decodes file", []string{"-t", "fmt1_us.tags", "-e", "-l"}, decFileOut},
		{"fmt1+uctags+slash -E re-escapes file", []string{"-t", "fmt1_us.tags", "-e", "-E", "-l"}, decFileEscOut},
		{"ectags+slash keeps file raw", []string{"-t", "ectags_slash.tags", "-e", "-l"}, rawFileOut},
		{"uctags+backslash keeps file raw", []string{"-t", "uctags_bs.tags", "-e", "-l"}, rawFileOut},
		{"fmt1 noext still decodes name", []string{"-t", "fmt1_noext.tags", "-l"}, "a\tb\tdir\\\\sub\\tf.go\t/^pat\\t\\\\$/\n"},
		{"fmt2 noext -E re-escapes name only", []string{"-t", "fmt2_noext.tags", "-E", "-l"}, "a\\tb\tdir\\\\sub\\tf.go\t/^pat\\t\\\\$/\n"},
		{"no-uctags ctrl byte in file stays raw even under -E", []string{"-t", "ctrl_raw.tags", "-E", "-l"}, "Foo\ta\x01b\\\\c\t1\n"},
		{"uctags+slash decodes ctrl and backslash in file", []string{"-t", "ctrl_us.tags", "-l"}, "Foo\ta\x01b\\c\td\t1\n"},
		{"uctags+slash -E re-escapes ctrl and backslash in file", []string{"-t", "ctrl_us.tags", "-E", "-l"}, "Foo\ta\\x01b\\\\c\\td\t1\n"},
		{"pseudo-tags -D -E remain raw", []string{"-t", "pseudo_esc.tags", "-D", "-E"}, "!_TAG_FILE_FORMAT\t2\t//\n!_TAG_PROC_CWD\t/tmp/a\\\\b\\tc/\t//\n"},
		{"pseudo-tags -P -E -l remain raw", []string{"-t", "pseudo_esc.tags", "-P", "-E", "-l"}, "!_TAG_FILE_FORMAT\t2\t//\n!_TAG_PROC_CWD\t/tmp/a\\\\b\\tc/\t//\nFoo\ta.go\t1\n"},
		{"sorted escaped lookup matches decoded name", []string{"-t", "sorted_esc.tags", "a\x7fb"}, "a\x7fb\tf1.go\t1\n"},
		{"sorted escaped lookup misses raw escape spelling", []string{"-t", "sorted_esc.tags", `a\x7fb`}, ""},
		{"sorted escaped lookup finds neighbors", []string{"-t", "sorted_esc.tags", "ab"}, "ab\tf2.go\t2\n"},
		{"malformed lines skipped without failing", []string{"-t", "malformed_mix.tags", "-l"}, "First\ta.go\t1\nEmptyFile\t\t3\nLast\tc.go\t4\n"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := h.exec("", append([]string{"readtags"}, tc.args...)...)
			if r.err != nil || r.result.Status != 0 {
				t.Fatalf("unexpected failure: status=%d err=%v stderr=%q", r.result.Status, r.err, r.stderr)
			}
			if r.stdout != tc.wantOut {
				t.Fatalf("stdout=%q want=%q", r.stdout, tc.wantOut)
			}
			if oracle != "" {
				oOut, oErr, oCode := runOracleReadtags(t, h.root, "", tc.args...)
				if oCode != r.result.Status || oOut != r.stdout {
					t.Fatalf("oracle mismatch for %v:\nnative: rc=%d out=%q\noracle: rc=%d out=%q err=%q",
						tc.args, r.result.Status, r.stdout, oCode, oOut, oErr)
				}
			}
		})
	}
}

func TestReadtagsDebugPrintXNilAndRawFieldLookup(t *testing.T) {
	h := newHarness(t, map[string]string{
		"tags": strings.Join([]string{
			"!_TAG_FILE_FORMAT\t2\t/extended/",
			"!_TAG_FILE_SORTED\t1\t/sorted/",
			"SearchSocket\tdemo.c\t/^int SearchSocket(void) {return 2;}$/;\"\tf\tline:2",
			"SearchSource\tdemo.c\t/^int SearchSource(void) {return 1;}$/;\"\tf\tline:1",
		}, "\n") + "\n",
	})

	t.Run("debug emits search trace to stderr", func(t *testing.T) {
		r := h.exec("", "readtags", "--debug", "-", "SearchSource")
		if r.err != nil || r.result.Status != 0 {
			t.Fatalf("status=%d err=%v stderr=%q", r.result.Status, r.err, r.stderr)
		}
		wantOut := "SearchSource\tdemo.c\t/^int SearchSource(void) {return 1;}$/\n"
		if r.stdout != wantOut {
			t.Fatalf("stdout=%q want=%q", r.stdout, wantOut)
		}
		wantErr := "readtags: searching for \"SearchSource\" in \"tags\"\n"
		if r.stderr != wantErr {
			t.Fatalf("stderr=%q want=%q", r.stderr, wantErr)
		}
	})

	t.Run("filter printX prints expression once before evaluating tags", func(t *testing.T) {
		r := h.exec("", "readtags", "-Q", `(not (null? (printX $name)))`, "-ne", "-l")
		if r.err != nil || r.result.Status != 0 {
			t.Fatalf("status=%d err=%v stderr=%q", r.result.Status, r.err, r.stderr)
		}
		if r.stderr != "$name\n" {
			t.Fatalf("stderr=%q want %q", r.stderr, "$name\n")
		}
	})

	t.Run("formatter printX prints expression once before evaluating tags", func(t *testing.T) {
		r := h.exec("", "readtags", "-F", `(list (printX $name) #t)`, "-ne", "-l")
		if r.err != nil || r.result.Status != 0 {
			t.Fatalf("status=%d err=%v stderr=%q", r.result.Status, r.err, r.stderr)
		}
		if r.stdout != "SearchSocket\nSearchSource\n" {
			t.Fatalf("stdout=%q want %q", r.stdout, "SearchSocket\nSearchSource\n")
		}
		if r.stderr != "$name\n" {
			t.Fatalf("stderr=%q want %q", r.stderr, "$name\n")
		}
	})

	t.Run("sorter printX prints each expression once", func(t *testing.T) {
		r := h.exec("", "readtags", "-S", `(<> (printX $name) (printX &name))`, "-ne", "-l")
		if r.err != nil || r.result.Status != 0 {
			t.Fatalf("status=%d err=%v stderr=%q", r.result.Status, r.err, r.stderr)
		}
		if r.stderr != "$name\n&name\n" {
			t.Fatalf("stderr=%q want %q", r.stderr, "$name\n&name\n")
		}
	})

	t.Run("formatter list with nil suppresses output", func(t *testing.T) {
		r := h.exec("", "readtags", "-F", `(list (nil $name) #t)`, "-ne", "-l")
		if r.err != nil || r.result.Status != 0 {
			t.Fatalf("status=%d err=%v stderr=%q", r.result.Status, r.err, r.stderr)
		}
		if r.stdout != "" || r.stderr != "" {
			t.Fatalf("got stdout=%q stderr=%q, want both empty", r.stdout, r.stderr)
		}
	})

	t.Run("dollar kind does not match shorthand kind field", func(t *testing.T) {
		r := h.exec("", "readtags", "-F", `(list ($ "kind") #t)`, "-ne", "-l")
		if r.err != nil || r.result.Status != 0 {
			t.Fatalf("status=%d err=%v stderr=%q", r.result.Status, r.err, r.stderr)
		}
		if r.stdout != "\n\n" || r.stderr != "" {
			t.Fatalf("got stdout=%q stderr=%q, want stdout=%q stderr=%q", r.stdout, r.stderr, "\n\n", "")
		}
	})
}
