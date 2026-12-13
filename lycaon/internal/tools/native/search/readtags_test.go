package search

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/sourcecatalog"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
)

const pinnedReadtagsOracle = "/tmp/pw-ics-oracles-darwin-arm64/bin/readtags"

func oracleReadtagsPath() string {
	if fi, err := os.Stat(pinnedReadtagsOracle); err == nil && !fi.IsDir() {
		return pinnedReadtagsOracle
	}
	return ""
}

func runOracleReadtags(t *testing.T, dir, stdin string, args ...string) (string, string, int) {
	t.Helper()
	bin := oracleReadtagsPath()
	if bin == "" {
		return "", "", -1
	}
	cmd := exec.Command(bin, args...)
	cmd.Dir = dir
	cmd.Env = []string{"LC_ALL=C", "LANG=C", "PATH=/usr/bin:/bin"}
	if stdin != "" {
		cmd.Stdin = strings.NewReader(stdin)
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	code := 0
	if err != nil {
		if ee, ok := err.(*exec.ExitError); ok {
			code = ee.ExitCode()
		} else {
			t.Fatalf("oracle readtags exec failed: %v", err)
		}
	}
	return stdout.String(), stderr.String(), code
}

const sampleRichTags = `!_TAG_FILE_FORMAT	2	/extended format/
!_TAG_FILE_SORTED	1	/0=unsorted, 1=sorted, 2=foldcase/
!_TAG_PROC_CWD	/tmp/proj/	//
-dash	sub/d.go	5;"	kind:variable	line:5
Alpha	src/../src/a.go	/^func Alpha() {$/;"	f	line:10	scope:class:MyClass	typeref:typename:int	inherits:Base,Mixin	roles:def,export	file:	end:25	nth:1
Alpha	src/a2.go	42;"	kind:function	line:42	access:public
Beta	./b.go	20;"	kind:variable	access:public
Gamma	c.go	/^func Gamma() {$/;"	kind:function	line:30
a\tb	dir\\sub\tc.go	/^line\twith\\slash$/;"	kind:function	line:5	class:Outer	signature:(int x)
`

func TestReadtagsDifferentialConcreteAndDSL(t *testing.T) {
	h := newHarness(t, map[string]string{
		"tags": sampleRichTags,
		"unsorted.tags": strings.Join([]string{
			"!_TAG_FILE_FORMAT\t2\t/extended/",
			"!_TAG_FILE_SORTED\t0\t/unsorted/",
			"Zeta\tz.go\t10;\"\tkind:function\tline:10",
			"Alpha\ta.go\t2;\"\tkind:function\tline:2",
		}, "\n") + "\n",
		"fold.tags": strings.Join([]string{
			"!_TAG_FILE_FORMAT\t2\t/extended/",
			"!_TAG_FILE_SORTED\t2\t/foldcase/",
			"alpha\ta.go\t1;\"\tkind:function\tline:1",
			"Beta\tb.go\t2;\"\tkind:function\tline:2",
		}, "\n") + "\n",
	})

	cases := []struct {
		name      string
		stdin     string
		args      []string
		wantOut   string
		wantCode  int
		skipOrcl  bool
	}{
		{
			name:     "default implicit tags list",
			args:     []string{"-l"},
			wantOut:  "-dash\tsub/d.go\t5\nAlpha\tsrc/../src/a.go\t/^func Alpha() {$/\nAlpha\tsrc/a2.go\t42\nBeta\t./b.go\t20\nGamma\tc.go\t/^func Gamma() {$/\na\tb\tdir\\\\sub\\tc.go\t/^line\\twith\\\\slash$/\n",
			wantCode: 0,
		},
		{
			name:     "extension fields without line number",
			args:     []string{"-e", "Alpha"},
			wantOut:  "Alpha\tsrc/../src/a.go\t/^func Alpha() {$/;\"\tkind:f\tfile:\tscope:class:MyClass\ttyperef:typename:int\tinherits:Base,Mixin\troles:def,export\tend:25\tnth:1\nAlpha\tsrc/a2.go\t42;\"\tkind:function\taccess:public\n",
			wantCode: 0,
		},
		{
			name:     "extension fields with line number",
			args:     []string{"-ne", "Alpha"},
			wantOut:  "Alpha\tsrc/../src/a.go\t/^func Alpha() {$/;\"\tkind:f\tfile:\tline:10\tscope:class:MyClass\ttyperef:typename:int\tinherits:Base,Mixin\troles:def,export\tend:25\tnth:1\nAlpha\tsrc/a2.go\t42;\"\tkind:function\tline:42\taccess:public\n",
			wantCode: 0,
		},
		{
			name:     "line number without -e has no effect",
			args:     []string{"-n", "Beta"},
			wantOut:  "Beta\t./b.go\t20\n",
			wantCode: 0,
		},
		{
			name:     "escape output -E",
			args:     []string{"-E", "-e", "-l"},
			wantOut:  "-dash\tsub/d.go\t5;\"\tkind:variable\nAlpha\tsrc/../src/a.go\t/^func Alpha() {$/;\"\tkind:f\tfile:\tscope:class:MyClass\ttyperef:typename:int\tinherits:Base,Mixin\troles:def,export\tend:25\tnth:1\nAlpha\tsrc/a2.go\t42;\"\tkind:function\taccess:public\nBeta\t./b.go\t20;\"\tkind:variable\taccess:public\nGamma\tc.go\t/^func Gamma() {$/;\"\tkind:function\na\\tb\tdir\\\\sub\\tc.go\t/^line\\twith\\\\slash$/;\"\tkind:function\tclass:Outer\tsignature:(int x)\n",
			wantCode: 0,
		},
		{
			name:     "dash-leading name via - separator",
			args:     []string{"-", "-dash"},
			wantOut:  "-dash\tsub/d.go\t5\n",
			wantCode: 0,
		},
		{
			name:     "prefix match -p",
			args:     []string{"-p", "Al"},
			wantOut:  "Alpha\tsrc/../src/a.go\t/^func Alpha() {$/\nAlpha\tsrc/a2.go\t42\n",
			wantCode: 0,
		},
		{
			name:     "icase match -i",
			args:     []string{"-i", "beta"},
			wantOut:  "Beta\t./b.go\t20\n",
			wantCode: 0,
		},
		{
			name:     "complete name miss returns status 0 and empty stdout",
			args:     []string{"DoesNotExist"},
			wantOut:  "",
			wantCode: 0,
		},
		{
			name:     "pseudo tags -D",
			args:     []string{"-D"},
			wantOut:  "!_TAG_FILE_FORMAT\t2\t/extended format/\n!_TAG_FILE_SORTED\t1\t/0=unsorted, 1=sorted, 2=foldcase/\n!_TAG_PROC_CWD\t/tmp/proj/\t//\n",
			wantCode: 0,
		},
		{
			name:     "with pseudo tags -P",
			args:     []string{"-P", "Gamma"},
			wantOut:  "!_TAG_FILE_FORMAT\t2\t/extended format/\n!_TAG_FILE_SORTED\t1\t/0=unsorted, 1=sorted, 2=foldcase/\n!_TAG_PROC_CWD\t/tmp/proj/\t//\nGamma\tc.go\t/^func Gamma() {$/\n",
			wantCode: 0,
		},
		{
			name:     "canonicalize input -C",
			args:     []string{"-C", "Alpha"},
			wantOut:  "Alpha\tsrc/a.go\t/^func Alpha() {$/\nAlpha\tsrc/a2.go\t42\n",
			wantCode: 0,
		},
		{
			name:     "absolute input -A",
			args:     []string{"-A", "Alpha"},
			wantOut:  "Alpha\t/tmp/proj/src/a.go\t/^func Alpha() {$/\nAlpha\t/tmp/proj/src/a2.go\t42\n",
			wantCode: 0,
		},
		{
			name:     "stdin -t -",
			stdin:    "Foo\tfoo.go\t7;\"\tkind:function\tline:7\nBar\tbar.go\t9;\"\tkind:variable\tline:9\n",
			args:     []string{"-t", "-", "-ne", "Foo"},
			wantOut:  "Foo\tfoo.go\t7;\"\tkind:function\tline:7\n",
			wantCode: 0,
		},
		{
			name:     "unsorted file with -s0",
			args:     []string{"-t", "unsorted.tags", "-s0", "Alpha"},
			wantOut:  "Alpha\ta.go\t2\n",
			wantCode: 0,
		},
		{
			name:     "foldcase file with --override-sort-detection foldcase",
			args:     []string{"-t", "fold.tags", "--override-sort-detection", "foldcase", "-i", "ALPHA"},
			wantOut:  "alpha\ta.go\t1\n",
			wantCode: 0,
		},
		{
			name:     "filter -Q with boolean, numeric, string, and regex",
			args:     []string{"-Q", `(and (or (eq? $kind "f") (eq? $kind "function")) (not (eq? $file #f)) (#/^Al/ $name))`, "-l"},
			wantOut:  "Alpha\tsrc/../src/a.go\t/^func Alpha() {$/\n",
			wantCode: 0,
		},
		{
			name:     "filter -Q with prefix?, suffix?, substr?, <, >=, +, -",
			args:     []string{"-Q", `(and (prefix? $name "G") (suffix? $name "a") (substr? $input ".go") (>= $line (+ 20 10)) (< (- $line 5) 30))`, "-l"},
			wantOut:  "Gamma\tc.go\t/^func Gamma() {$/\n",
			wantCode: 0,
		},
		{
			name:     "sorter -S reverse name then line ascending with <or>",
			args:     []string{"-S", `(<or> (*- (<> $name &name)) (<> $line &line))`, "-Q", `(or (eq? $name "Alpha") (eq? $name "Beta") (eq? $name "Gamma"))`, "-l"},
			wantOut:  "Gamma\tc.go\t/^func Gamma() {$/\nBeta\t./b.go\t20\nAlpha\tsrc/../src/a.go\t/^func Alpha() {$/\nAlpha\tsrc/a2.go\t42\n",
			wantCode: 0,
		},
		{
			name:     "formatter -F with list, fields, regex captures, default, tr, downcase, upcase, cond",
			args:     []string{"-F", `(list $name "|" $line "|" (#/^([A-Z])(.*)$/ $name 1 "X") ":" (#/zzz/ $name 1 "NONE") "|" (tr (downcase $name) "aA") "|" (upcase (cond ((eq? $kind "variable") "var") (#t "other"))) "|" ($ "access" "none") #t)`, "-Q", `(or (eq? $name "Beta") (eq? $name "Gamma"))`, "-l"},
			wantOut:  "Beta|20|B:NONE|betA|VAR|public\nGamma|30|G:NONE|gAmmA|OTHER|none\n",
			wantCode: 0,
		},
		{
			name:     "formatter -F with scope, typeref, member, regexp-quote, string->regexp, string-append",
			args:     []string{"-F", `(list (if $scope (string-append $scope-kind ":" $scope-name) "no-scope") "|" $typeref-kind ":" $typeref-name "|" (if (and $inherits (member "Mixin" $inherits)) "INH" "NO") "|" (regexp-quote "a.b") "|" (if ((string->regexp "^Alpha$") $name) "MATCH" "NO") #t)`, "Alpha"},
			wantOut:  "class:MyClass|typename:int|INH|a\\.b|MATCH\nno-scope|:|NO|a\\.b|MATCH\n",
			wantCode: 0,
		},
		{
			name:     "version -v",
			args:     []string{"-v"},
			wantOut:  "6.2.0\n",
			wantCode: 0,
		},
		{
			name:     "help-expression filter",
			args:     []string{"-H", "filter"},
			wantOut:  "", // verified by oracle + substring check below
			wantCode: 0,
			skipOrcl: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			argv := append([]string{"readtags"}, tc.args...)
			r := h.exec(tc.stdin, argv...)
			if r.err != nil {
				t.Fatalf("unexpected err: %v (stderr=%q)", r.err, r.stderr)
			}
			if r.result.Status != tc.wantCode {
				t.Fatalf("status=%d want=%d stderr=%q", r.result.Status, tc.wantCode, r.stderr)
			}
			if tc.wantOut != "" || tc.name == "complete name miss returns status 0 and empty stdout" {
				if r.stdout != tc.wantOut {
					t.Fatalf("stdout mismatch:\ngot:  %q\nwant: %q", r.stdout, tc.wantOut)
				}
			} else if tc.name == "help-expression filter" {
				if !strings.Contains(r.stdout, "Filter expression:") || !strings.Contains(r.stdout, "$scope-name") {
					t.Fatalf("unexpected -H filter output: %q", r.stdout)
				}
			}

			if !tc.skipOrcl && oracleReadtagsPath() != "" {
				oOut, oErr, oCode := runOracleReadtags(t, h.root, tc.stdin, tc.args...)
				if oCode != r.result.Status || oOut != r.stdout {
					t.Fatalf("differential mismatch vs oracle readtags 6.2.0:\nargs: %v\nnative status=%d out=%q err=%q\noracle status=%d out=%q err=%q",
						tc.args, r.result.Status, r.stdout, r.stderr, oCode, oOut, oErr)
				}
			}
		})
	}
}

func TestReadtagsErrorPathsAndInputSelection(t *testing.T) {
	h := newHarness(t, map[string]string{
		"main.go": "package main\nfunc Hello() {}\n",
	})

	// Missing implicit tags file -> status 1 with diagnostic.
	r := h.exec("", "readtags", "-l")
	if r.result.Status != 1 || !strings.Contains(r.stderr, "cannot open tag file") {
		t.Fatalf("missing implicit tags: status=%d stderr=%q", r.result.Status, r.stderr)
	}

	// Missing explicit tags file -> status 1 with diagnostic.
	r = h.exec("", "readtags", "-t", "missing.tags", "-l")
	if r.result.Status != 1 || !strings.Contains(r.stderr, "missing.tags") {
		t.Fatalf("missing explicit tags: status=%d stderr=%q", r.result.Status, r.stderr)
	}

	// --project-tags combined with -t FILE -> rejected BEFORE opening either input.
	r = h.exec("", "readtags", "--project-tags", "-t", "nonexistent.tags", "-l")
	if r.result.Status != 1 || !strings.Contains(r.stderr, "cannot be combined") {
		t.Fatalf("conflict --project-tags + -t FILE: status=%d stderr=%q", r.result.Status, r.stderr)
	}

	// --project-tags combined with -t - -> rejected BEFORE opening either input.
	r = h.exec("foo\ta.go\t1\n", "readtags", "--project-tags", "-t", "-", "-l")
	if r.result.Status != 1 || !strings.Contains(r.stderr, "cannot be combined") {
		t.Fatalf("conflict --project-tags + -t -: status=%d stderr=%q", r.result.Status, r.stderr)
	}

	// No action specified -> status 1.
	r = h.exec("", "readtags", "--project-tags")
	if r.result.Status != 1 || !strings.Contains(r.stderr, "no action specified") {
		t.Fatalf("no action: status=%d stderr=%q", r.result.Status, r.stderr)
	}

	// Help text documents --project-tags and generated schema.
	r = h.exec("", "readtags", "-h")
	if r.result.Status != 0 || !strings.Contains(r.stdout, "--project-tags") || !strings.Contains(r.stdout, "Painted Wolf Code") {
		t.Fatalf("help output missing --project-tags docs: status=%d stdout=%q", r.result.Status, r.stdout)
	}
}

func TestReadtagsProjectTagsAndMaterializedOracle(t *testing.T) {
	h := newHarness(t, map[string]string{
		"pkg/alpha.go": "package pkg\n\ntype SearchSource struct{}\n\nfunc BuildIndex() {}\n",
		"pkg/beta.go":  "package pkg\n\nfunc BuildIndex() {}\n\nfunc Helper() {}\n",
	})
	cfgDir := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", cfgDir)
	t.Setenv("HOME", cfgDir)
	cat := sourcecatalog.New()
	t.Cleanup(func() { _ = cat.Drain(context.Background()) })
	h.owners.Catalog = cat

	// Verify single read-only effect mode.
	mode, ok := h.owners.SelectMode(requestFor(h, "readtags", "--project-tags", "-l").Argv)
	if !ok || mode != "always" {
		t.Fatalf("SelectMode = (%q, %v), want (always, true)", mode, ok)
	}

	// -D exposes Painted Wolf Code provenance pseudo-tags.
	rPseudo := h.exec("", "readtags", "--project-tags", "-D")
	if rPseudo.err != nil || rPseudo.result.Status != 0 {
		t.Fatalf("--project-tags -D failed: status=%d err=%v stderr=%q", rPseudo.result.Status, rPseudo.err, rPseudo.stderr)
	}
	for _, want := range []string{
		"!_TAG_FILE_FORMAT\t2\t",
		"!_TAG_FILE_SORTED\t1\t",
		"!_TAG_PROGRAM_NAME\tPainted Wolf Code\t//",
		"!_TAG_PROC_CWD\t",
	} {
		if !strings.Contains(rPseudo.stdout, want) {
			t.Fatalf("--project-tags -D missing %q in:\n%s", want, rPseudo.stdout)
		}
	}

	// Materialize full generated tags (-P -ne -l) into a real tags file and verify
	// that generated queries match the materialized tags oracle byte-for-byte!
	rAll := h.exec("", "readtags", "--project-tags", "-P", "-ne", "-l")
	if rAll.err != nil || rAll.result.Status != 0 {
		t.Fatalf("--project-tags -P -ne -l failed: status=%d err=%v stderr=%q", rAll.result.Status, rAll.err, rAll.stderr)
	}
	matPath := filepath.Join(h.root, "materialized.tags")
	testutil.FailErr(t, "write materialized tags", os.WriteFile(matPath, []byte(rAll.stdout), 0o644))

	queries := [][]string{
		{"-ne", "-l"},
		{"-ne", "BuildIndex"},
		{"-p", "-ne", "Search"},
		{"-i", "-ne", "helper"},
		{"-F", `(list $input ":" $line " " $name " [" $kind "]" #t)`, "-l"},
		{"-Q", `(eq? $kind "type")`, "-ne", "-l"},
		{"-S", `(*- (<> $name &name))`, "-ne", "-l"},
	}
	for _, q := range queries {
		genRun := h.exec("", append([]string{"readtags", "--project-tags"}, q...)...)
		matRun := h.exec("", append([]string{"readtags", "-t", "materialized.tags"}, q...)...)
		if genRun.err != nil || matRun.err != nil {
			t.Fatalf("query %v err: gen=%v mat=%v", q, genRun.err, matRun.err)
		}
		if genRun.stdout != matRun.stdout || genRun.result.Status != matRun.result.Status {
			t.Fatalf("generated vs materialized mismatch for %v:\ngen: %q\nmat: %q", q, genRun.stdout, matRun.stdout)
		}
		if oracleReadtagsPath() != "" {
			oOut, oErr, oCode := runOracleReadtags(t, h.root, "", append([]string{"-t", "materialized.tags"}, q...)...)
			if oCode != genRun.result.Status || oOut != genRun.stdout {
				t.Fatalf("generated vs oracle readtags mismatch for %v:\ngen:    %q (rc=%d)\noracle: %q (rc=%d err=%q)", q, genRun.stdout, genRun.result.Status, oOut, oCode, oErr)
			}
		}
	}

	// Subdirectory cwd emits paths relative to cwd.
	h.cwd = "pkg"
	rSub := h.exec("", "readtags", "--project-tags", "-ne", "Helper")
	if rSub.err != nil || rSub.result.Status != 0 {
		t.Fatalf("subdir --project-tags failed: status=%d err=%v stderr=%q", rSub.result.Status, rSub.err, rSub.stderr)
	}
	wantSub := "Helper\tbeta.go\t5;\"\tkind:function\tline:5\n"
	if rSub.stdout != wantSub {
		t.Fatalf("subdir output = %q, want %q", rSub.stdout, wantSub)
	}
}

func TestReadtagsProjectTagsOutsideAttachedCheckout(t *testing.T) {
	h := newHarness(t, map[string]string{
		"main.go": "package main\nfunc Main() {}\n",
	})
	outsideDir := t.TempDir()
	resolvedOutside, err := filepath.EvalSymlinks(outsideDir)
	testutil.FailErr(t, "eval outside symlinks", err)
	h.tc.Source.Roots = []projectroot.RootRef{{ID: "ext", Path: resolvedOutside, External: true}}
	paths, err := projectpaths.NewProgramPaths(t.Context(), h.boundary, h.tc, resolvedOutside)
	testutil.FailErr(t, "bind outside cwd", err)

	req := requestFor(h, "readtags", "--project-tags", "-l")
	var stdout, stderr bytes.Buffer
	res, runErr := invokeSearch(h.owners, t.Context(), h.tc, paths, h.dispatch, req, commandprogram.Streams{
		Output: &stdout,
		Error:  &stderr,
	})
	if runErr != nil {
		t.Fatalf("unexpected error: %v", runErr)
	}
	if res.Status != 1 || !strings.Contains(stderr.String(), "unavailable outside an attached project checkout") {
		t.Fatalf("outside checkout: status=%d stderr=%q", res.Status, stderr.String())
	}
}

func TestReadtagsExprBoundsAndCancellation(t *testing.T) {
	h := newHarness(t, map[string]string{
		"tags": "Alpha\ta.go\t10;\"\tkind:function\tline:10\nBeta\tb.go\t20;\"\tkind:variable\tline:20\n",
	})

	// 1. Nesting depth: at limit succeeds, over limit refuses.
	h.owners.overrides = map[string]int64{"readtags_expr_depth": 3}
	atDepth := h.exec("", "readtags", "-Q", `(and (or (eq? $name "Alpha")))`, "-l")
	if atDepth.err != nil || atDepth.result.Status != 0 || !strings.Contains(atDepth.stdout, "Alpha") {
		t.Fatalf("at-limit depth failed: status=%d err=%v out=%q", atDepth.result.Status, atDepth.err, atDepth.stdout)
	}
	overDepth := h.exec("", "readtags", "-Q", `(and (or (not (eq? $name "Beta"))))`, "-l")
	overDepth.refused(t, "over-limit depth", "COMMAND_LIMIT_EXCEEDED")

	// 2. Token bytes: at limit succeeds, over limit refuses.
	h.owners.overrides = map[string]int64{"readtags_expr_token_bytes": 5}
	atTok := h.exec("", "readtags", "-Q", `$name`, "-l")
	if atTok.err != nil || atTok.result.Status != 0 {
		t.Fatalf("at-limit token failed: status=%d err=%v", atTok.result.Status, atTok.err)
	}
	overTok := h.exec("", "readtags", "-Q", `$input`, "-l")
	overTok.refused(t, "over-limit token bytes", "COMMAND_LIMIT_EXCEEDED")

	// 3. AST nodes: at limit succeeds, over limit refuses.
	h.owners.overrides = map[string]int64{"readtags_expr_nodes": 4}
	atNodes := h.exec("", "readtags", "-Q", `(eq? $name "Alpha")`, "-l")
	if atNodes.err != nil || atNodes.result.Status != 0 {
		t.Fatalf("at-limit nodes failed: status=%d err=%v", atNodes.result.Status, atNodes.err)
	}
	overNodes := h.exec("", "readtags", "-Q", `(and (eq? $name "Alpha"))`, "-l")
	overNodes.refused(t, "over-limit nodes", "COMMAND_LIMIT_EXCEEDED")

	// 4. Evaluation work steps: at limit succeeds, over limit refuses.
	h.owners.overrides = map[string]int64{"readtags_expr_work": 10}
	atWork := h.exec("", "readtags", "-Q", `(eq? $name "Alpha")`, "-l")
	if atWork.err != nil || atWork.result.Status != 0 {
		t.Fatalf("at-limit work failed: status=%d err=%v", atWork.result.Status, atWork.err)
	}
	h.owners.overrides = map[string]int64{"readtags_expr_work": 3}
	overWork := h.exec("", "readtags", "-Q", `(eq? $name "Alpha")`, "-l")
	overWork.refused(t, "over-limit work", "COMMAND_LIMIT_EXCEEDED")

	// 5. Input bytes cap: over limit refuses.
	h.owners.overrides = map[string]int64{"readtags_input_bytes": 16}
	overInput := h.exec("", "readtags", "-l")
	overInput.refused(t, "over-limit input bytes", "COMMAND_LIMIT_EXCEEDED")

	// 6. Cancellation returns ProducerInterrupted (status 130).
	h.owners.overrides = nil
	cancelCtx, cancel := context.WithCancel(t.Context())
	cancel()
	req := requestFor(h, "readtags", "-l")
	var stdout, stderr bytes.Buffer
	res, err := invokeSearch(h.owners, cancelCtx, h.tc, mustPaths(t, h), h.dispatch, req, commandprogram.Streams{
		Output: &stdout,
		Error:  &stderr,
	})
	if err == nil || res.Terminal != toolcontract.ProducerInterrupted || res.Status != 130 {
		t.Fatalf("cancelled run: res=%+v err=%v", res, err)
	}
}
