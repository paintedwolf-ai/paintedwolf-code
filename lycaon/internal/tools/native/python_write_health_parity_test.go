package native

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/config"
	"github.com/lycaon/lycaon/config/configtest"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/pythondocuments"
	"github.com/lycaon/lycaon/internal/pythonruntime"
	"github.com/lycaon/lycaon/internal/syntaxhealth"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	nativefixture "github.com/lycaon/lycaon/internal/tools/native/internal/testfixture"
	"github.com/lycaon/lycaon/internal/tools/readcaps"
)

type ct11ParityCase struct {
	name            string
	filename        string
	beforeAbsent    bool
	before          string
	after           string
	wantCode        policycode.Code // empty means allowed
	wantTransition  syntaxhealth.Transition
	wantNewPath     bool
	wantLanguage    string
	parseConfigYAML string
}

// ct11BaselineParityCases pins the native-vs-Python A12 parity matrix so the
// expected outcomes remain verifiable even after native edit entry points are
// retired in later milestone cards.
func ct11BaselineParityCases() []ct11ParityCase {
	brokenTwoFaults := "package p\n\nfunc A( {\n\treturn 1\n}\n\nfunc B( {\n\treturn 2\n}\n"
	brokenOneFault := "package p\n\nfunc A() int {\n\treturn 1\n}\n\nfunc B( {\n\treturn 2\n}\n"
	brokenSameFault := "package p\n\nfunc A( {\n\treturn 99\n}\n\nfunc B( {\n\treturn 2\n}\n"
	pathologicalBash := "  log) printf '%s' x ;;\n" + strings.Repeat("  local va=\"${arr[@]:-}\"\n  if [[ -n \"${v}\" ]]; then printf '%s' \"${v}\"; fi\n", 160)

	return []ct11ParityCase{
		{
			name:         "clean_to_clean_go",
			filename:     "a.go",
			beforeAbsent: false,
			before:       cleanGoFixture,
			after:        strings.Replace(cleanGoFixture, "return 1", "return 42", 1),
		},
		{
			name:           "clean_to_broken_go",
			filename:       "a.go",
			beforeAbsent:   false,
			before:         cleanGoFixture,
			after:          strings.Replace(cleanGoFixture, "return 1", "return (1", 1),
			wantCode:       policycode.MutationBrokeParse,
			wantTransition: syntaxhealth.TransitionBrokeClean,
			wantNewPath:    false,
			wantLanguage:   "go",
		},
		{
			name:         "new_file_clean_python",
			filename:     "new_ok.py",
			beforeAbsent: true,
			after:        "def greet(name):\n    return f'hello {name}'\n",
		},
		{
			name:           "new_file_broken_python",
			filename:       "new_bad.py",
			beforeAbsent:   true,
			after:          "def broken(:\n    pass\n",
			wantCode:       policycode.MutationBrokeParse,
			wantTransition: syntaxhealth.TransitionNewFileBroken,
			wantNewPath:    true,
			wantLanguage:   "python",
		},
		{
			name:         "broken_to_clean_go",
			filename:     "repair.go",
			beforeAbsent: false,
			before:       brokenTwoFaults,
			after:        cleanGoFixture,
		},
		{
			name:         "broken_to_improving_go",
			filename:     "repair.go",
			beforeAbsent: false,
			before:       brokenTwoFaults,
			after:        brokenOneFault,
		},
		{
			name:           "broken_to_regressing_go",
			filename:       "repair.go",
			beforeAbsent:   false,
			before:         brokenTwoFaults,
			after:          brokenSameFault,
			wantCode:       policycode.MutationRepairNotImproved,
			wantTransition: syntaxhealth.TransitionRepairRegressed,
			wantNewPath:    false,
			wantLanguage:   "go",
		},
		{
			name:         "unsupported_language_text",
			filename:     "notes.txt",
			beforeAbsent: false,
			before:       "one\ntwo\n",
			after:        "one\nTWO ((\n",
		},
		{
			name:         "html_ampersand_clean",
			filename:     "index.html",
			beforeAbsent: true,
			after:        "<!doctype html><html><body><p>Fish & chips</p></body></html>\n",
		},
		{
			name:           "html_malformed_broken",
			filename:       "index.html",
			beforeAbsent:   true,
			after:          "<!doctype html><html><body><p class=\"broken></body></html>\n",
			wantCode:       policycode.MutationBrokeParse,
			wantTransition: syntaxhealth.TransitionNewFileBroken,
			wantNewPath:    true,
			wantLanguage:   "html",
		},
		{
			name:           "xml_doctype_entity_parity",
			filename:       "doc.xml",
			beforeAbsent:   true,
			after:          `<?xml version="1.0"?><!DOCTYPE root [<!ENTITY ext SYSTEM "http://127.0.0.1/xxe">]><root>safe</root>`,
			wantCode:       policycode.MutationBrokeParse,
			wantTransition: syntaxhealth.TransitionNewFileBroken,
			wantNewPath:    true,
		},
		{
			name:           "python_structural_short_string_fault",
			filename:       "app.py",
			beforeAbsent:   false,
			before:         "print('ready')\n",
			after:          "print(f\"Words: {words}\nCharacters: {chars}\")\n",
			wantCode:       policycode.MutationBrokeParse,
			wantTransition: syntaxhealth.TransitionBrokeClean,
			wantNewPath:    false,
			wantLanguage:   "python",
		},
		{
			name:            "bash_validation_timeout_incomplete",
			filename:        "script.sh",
			beforeAbsent:    false,
			before:          "echo original\n",
			after:           pathologicalBash,
			wantCode:        policycode.MutationParseIncomplete,
			wantTransition:  syntaxhealth.TransitionParseIncomplete,
			wantNewPath:     false,
			wantLanguage:    "bash",
			parseConfigYAML: "version: 1\nvalidation_timeout_ms: 1\nanalysis_timeout_ms: 5000\n",
		},
		{
			name:            "invalid_parse_config_failed",
			filename:        "cfg.go",
			beforeAbsent:    false,
			before:          cleanGoFixture,
			after:           strings.Replace(cleanGoFixture, "return 1", "return 2", 1),
			wantCode:        policycode.MutationParseFailed,
			wantTransition:  syntaxhealth.TransitionParseFailed,
			wantNewPath:     false,
			wantLanguage:    "go",
			parseConfigYAML: "version: 99\nvalidation_timeout_ms: 1000\nanalysis_timeout_ms: 1000\n",
		},
	}
}

func newCT11PythonHarness(t *testing.T, dir string, op string) (*pythondocuments.OverlayAdapter, tools.ToolContext, *recordingPythonLedger, *PythonMutationDoor) {
	t.Helper()
	recLedger := &recordingPythonLedger{fakeSourceLedger: &fakeSourceLedger{}}
	tctx := provenanceCtx(dir, recLedger.fakeSourceLedger)
	tctx.Source.SourceLedger = recLedger
	tctx.Identity.SessionID = "sess-ct11"
	tctx.Identity.Agent = "coordinator"
	tctx.Identity.ToolCallID = "call-ct11"
	tctx.Effects.Out = &tools.ToolInvocationOut{}

	roots := []pythondocuments.HostRootConfig{{ID: "r1", Dir: dir}}
	door := NewPythonMutationDoor(tctx, roots).WithOperation(op)
	store := pythondocuments.NewHostDocumentStore(roots, nil, door)
	overlay := pythondocuments.NewOverlayAdapter(pythondocuments.OverlayConfig{
		ExecutionID: "exec-ct11",
		Store:       store,
		Roots:       []pythondocuments.RootSpec{{ID: "r1", Label: "workspace", Default: true}},
	})
	return overlay, tctx, recLedger, door
}

func assertSemanticRejectParity(t *testing.T, label string, nativeReject, pythonReject *toolrejection.ToolReject, wantPythonOp string) {
	t.Helper()
	if nativeReject == nil && pythonReject == nil {
		return
	}
	if nativeReject == nil || pythonReject == nil {
		t.Fatalf("%s: reject presence mismatch: native=%v python=%v", label, nativeReject, pythonReject)
	}
	if nativeReject.Code != pythonReject.Code {
		t.Fatalf("%s: reject code mismatch: native=%q python=%q", label, nativeReject.Code, pythonReject.Code)
	}
	if pythonReject.Data["tool"] != wantPythonOp {
		t.Fatalf("%s: python reject tool = %v, want %q", label, pythonReject.Data["tool"], wantPythonOp)
	}
	// Every semantic fact except the operation label ("tool") must match identically.
	semanticKeys := []string{
		"path",
		"mutation_new_path",
		"syntax_transition",
		"parse_status",
		"parse_language",
		"parse_phase",
		"parse_reason",
		"parse_syntax_error",
		"parse_timed_out",
		"parse_canceled",
		"after_syntax_burden",
		"before_parse_status",
		"before_syntax_burden",
		"syntax_diagnostics",
		"parse_errors",
		"syntax_diagnostics_truncated",
		"parse_error",
		"syntax_diagnostic",
		"parse_timeout_ms",
		"parse_source_bytes",
	}
	for _, key := range semanticKeys {
		nv, nok := nativeReject.Data[key]
		pv, pok := pythonReject.Data[key]
		if nok != pok {
			t.Fatalf("%s: fact %q presence mismatch: native=%v (%v) python=%v (%v)", label, key, nok, nv, pok, pv)
		}
		if nok && !reflect.DeepEqual(nv, pv) {
			t.Fatalf("%s: fact %q mismatch:\n  native=%#v\n  python=%#v", label, key, nv, pv)
		}
	}
}

// TestCT11NativeVsPythonSyntaxHealthParity verifies A12 parity between native
// WriteTool and Portable Python source publication across the full taxonomy.
func TestCT11NativeVsPythonSyntaxHealthParity(t *testing.T) {
	for _, tc := range ct11BaselineParityCases() {
		t.Run(tc.name, func(t *testing.T) {
			if tc.parseConfigYAML != "" {
				configtest.Overlay(t, map[config.Rel]string{config.SourceParsing: tc.parseConfigYAML})
			}

			// 1. Native baseline run.
			nativeDir := t.TempDir()
			if !tc.beforeAbsent {
				testutil.FailErr(t, "seed native file", os.WriteFile(filepath.Join(nativeDir, tc.filename), []byte(tc.before), 0o644))
			}
			writeTool := &WriteTool{Boundary: nativefixture.Boundary(t)}
			_, nativeErr := writeTool.Run(context.Background(), map[string]any{
				"path":    tc.filename,
				"content": tc.after,
			}, nativefixture.Context(nativeDir))
			var nativeReject *toolrejection.ToolReject
			if nativeErr != nil && !errors.As(nativeErr, &nativeReject) {
				t.Fatalf("native non-reject error: %v", nativeErr)
			}

			// 2. Portable Python run (direct "python" operation).
			pyDir := t.TempDir()
			if !tc.beforeAbsent {
				testutil.FailErr(t, "seed python file", os.WriteFile(filepath.Join(pyDir, tc.filename), []byte(tc.before), 0o644))
			}
			overlay, tctx, _, _ := newCT11PythonHarness(t, pyDir, "python")
			flags := pythonruntime.OpenWrite | pythonruntime.OpenCreate | pythonruntime.OpenTruncate
			f, errno := overlay.Open(context.Background(), pythonruntime.OpenRequest{Path: tc.filename, Flags: flags})
			if errno != pythonruntime.ErrnoSuccess {
				t.Fatalf("overlay open %s: %v", tc.filename, errno)
			}
			if _, werr := f.Write([]byte(tc.after)); werr != pythonruntime.ErrnoSuccess {
				t.Fatalf("overlay write %s: %v", tc.filename, werr)
			}
			_ = f.Close()
			report, pyErr := overlay.Settle(context.Background(), true)
			var pyReject *toolrejection.ToolReject
			if pyErr != nil && !errors.As(pyErr, &pyReject) {
				t.Fatalf("python non-reject error: %v", pyErr)
			}

			// 3. Verify pinned expectations & native/Python parity.
			if tc.wantCode.IsZero() {
				if nativeErr != nil || pyErr != nil {
					t.Fatalf("expected allow; nativeErr=%v pyErr=%v", nativeErr, pyErr)
				}
				gotNative, err := os.ReadFile(filepath.Join(nativeDir, tc.filename))
				testutil.FailErr(t, "read native result", err)
				gotPy, err := os.ReadFile(filepath.Join(pyDir, tc.filename))
				testutil.FailErr(t, "read python result", err)
				if string(gotNative) != tc.after || string(gotPy) != tc.after {
					t.Fatalf("committed bytes mismatch: native=%q python=%q want=%q", gotNative, gotPy, tc.after)
				}
				if len(report.Published) != 1 {
					t.Fatalf("expected 1 published change, got %+v", report.Published)
				}
				if len(tctx.Effects.Out.FileEdits) != 1 {
					t.Fatalf("expected 1 recorded FileEdit on allow, got %+v", tctx.Effects.Out.FileEdits)
				}
				return
			}

			if nativeReject == nil || nativeReject.Code != tc.wantCode {
				t.Fatalf("native reject = %v, want %q", nativeErr, tc.wantCode)
			}
			if pyReject == nil || pyReject.Code != tc.wantCode {
				t.Fatalf("python reject = %v, want %q", pyErr, tc.wantCode)
			}
			if pyReject.Data["syntax_transition"] != string(tc.wantTransition) {
				t.Fatalf("syntax_transition = %v, want %q", pyReject.Data["syntax_transition"], tc.wantTransition)
			}
			if pyReject.Data["mutation_new_path"] != tc.wantNewPath {
				t.Fatalf("mutation_new_path = %v, want %v", pyReject.Data["mutation_new_path"], tc.wantNewPath)
			}
			if tc.wantLanguage != "" && pyReject.Data["parse_language"] != tc.wantLanguage {
				t.Fatalf("parse_language = %v, want %q", pyReject.Data["parse_language"], tc.wantLanguage)
			}
			assertSemanticRejectParity(t, tc.name, nativeReject, pyReject, "python")

			// Rejected candidate must NOT commit, must NOT appear in Published, and must produce NO FileEdit/reach note.
			if len(report.Published) != 0 || report.CleanCompletion {
				t.Fatalf("rejected settlement should have 0 published & CleanCompletion=false: %+v", report)
			}
			if len(tctx.Effects.Out.FileEdits) != 0 {
				t.Fatalf("rejected candidate must produce no FileEdit/reach note, got %+v", tctx.Effects.Out.FileEdits)
			}
			if tc.beforeAbsent {
				if _, statErr := os.Stat(filepath.Join(pyDir, tc.filename)); !os.IsNotExist(statErr) {
					t.Fatalf("rejected new file must remain absent, statErr=%v", statErr)
				}
			} else {
				gotPy, err := os.ReadFile(filepath.Join(pyDir, tc.filename))
				testutil.FailErr(t, "read preserved python file", err)
				if string(gotPy) != tc.before {
					t.Fatalf("rejected overwrite mutated disk: got %q want %q", gotPy, tc.before)
				}
			}
		})
	}
}

func TestCT11OverlayCollapseAndGuestErrorDiscard(t *testing.T) {
	t.Run("broken then repaired in overlay commits clean final bytes", func(t *testing.T) {
		dir := t.TempDir()
		testutil.FailErr(t, "seed a.go", os.WriteFile(filepath.Join(dir, "a.go"), []byte(cleanGoFixture), 0o644))
		overlay, _, _, _ := newCT11PythonHarness(t, dir, "python")

		// First write broken bytes into overlay.
		f, errno := overlay.Open(context.Background(), pythonruntime.OpenRequest{
			Path:  "a.go",
			Flags: pythonruntime.OpenWrite | pythonruntime.OpenTruncate,
		})
		if errno != pythonruntime.ErrnoSuccess {
			t.Fatalf("open 1: %v", errno)
		}
		_, _ = f.Write([]byte("package p\nfunc Broken( {\n"))
		_ = f.Close()

		// Then repair in overlay before settlement.
		repaired := strings.Replace(cleanGoFixture, "return 1", "return 7", 1)
		f2, errno := overlay.Open(context.Background(), pythonruntime.OpenRequest{
			Path:  "a.go",
			Flags: pythonruntime.OpenWrite | pythonruntime.OpenTruncate,
		})
		if errno != pythonruntime.ErrnoSuccess {
			t.Fatalf("open 2: %v", errno)
		}
		_, _ = f2.Write([]byte(repaired))
		_ = f2.Close()

		report, err := overlay.Settle(context.Background(), true)
		testutil.FailErr(t, "settle collapsed clean overlay", err)
		if len(report.Published) != 1 {
			t.Fatalf("expected 1 published change, got %+v", report.Published)
		}
		got, err := os.ReadFile(filepath.Join(dir, "a.go"))
		testutil.FailErr(t, "read committed a.go", err)
		if string(got) != repaired {
			t.Fatalf("got %q want %q", got, repaired)
		}
	})

	t.Run("guest execution error discards unpublished operations", func(t *testing.T) {
		dir := t.TempDir()
		testutil.FailErr(t, "seed a.go", os.WriteFile(filepath.Join(dir, "a.go"), []byte(cleanGoFixture), 0o644))
		overlay, tctx, _, _ := newCT11PythonHarness(t, dir, "python")

		f, errno := overlay.Open(context.Background(), pythonruntime.OpenRequest{
			Path:  "a.go",
			Flags: pythonruntime.OpenWrite | pythonruntime.OpenTruncate,
		})
		if errno != pythonruntime.ErrnoSuccess {
			t.Fatalf("open: %v", errno)
		}
		_, _ = f.Write([]byte(strings.Replace(cleanGoFixture, "return 1", "return 99", 1)))
		_ = f.Close()

		report, err := overlay.Settle(context.Background(), false)
		testutil.FailErr(t, "settle on guest error", err)
		if report.CleanCompletion || len(report.Published) != 0 || len(report.Discarded) != 1 {
			t.Fatalf("unexpected discard report: %+v", report)
		}
		if len(tctx.Effects.Out.FileEdits) != 0 {
			t.Fatalf("guest error must produce no FileEdits, got %+v", tctx.Effects.Out.FileEdits)
		}
		got, err := os.ReadFile(filepath.Join(dir, "a.go"))
		testutil.FailErr(t, "read a.go", err)
		if string(got) != cleanGoFixture {
			t.Fatalf("disk changed on guest error: %q", got)
		}
	})
}

func TestCT11ModifiedAndUnchangedMoves(t *testing.T) {
	t.Run("modified-bytes move to broken new destination leaves source intact", func(t *testing.T) {
		dir := t.TempDir()
		testutil.FailErr(t, "seed src.go", os.WriteFile(filepath.Join(dir, "src.go"), []byte(cleanGoFixture), 0o644))
		overlay, tctx, _, _ := newCT11PythonHarness(t, dir, "python")

		f, errno := overlay.Open(context.Background(), pythonruntime.OpenRequest{
			Path:  "src.go",
			Flags: pythonruntime.OpenRead | pythonruntime.OpenWrite | pythonruntime.OpenTruncate,
		})
		if errno != pythonruntime.ErrnoSuccess {
			t.Fatalf("open src.go: %v", errno)
		}
		_, _ = f.Write([]byte("package p\nfunc Broken( {\n"))
		_ = f.Close()
		if rerr := overlay.Rename(context.Background(), "src.go", "dst.go"); rerr != pythonruntime.ErrnoSuccess {
			t.Fatalf("rename src.go -> dst.go: %v", rerr)
		}

		report, err := overlay.Settle(context.Background(), true)
		var reject *toolrejection.ToolReject
		if !errors.As(err, &reject) || reject.Code != policycode.MutationBrokeParse {
			t.Fatalf("err = %v, want MUTATION_BROKE_PARSE", err)
		}
		if reject.Data["path"] != "dst.go" || reject.Data["mutation_new_path"] != true {
			t.Fatalf("unexpected move reject data: %+v", reject.Data)
		}
		if len(report.Published) != 0 || len(tctx.Effects.Out.FileEdits) != 0 {
			t.Fatalf("refused move must commit nothing: report=%+v edits=%+v", report, tctx.Effects.Out.FileEdits)
		}
		if _, statErr := os.Stat(filepath.Join(dir, "dst.go")); !os.IsNotExist(statErr) {
			t.Fatalf("refused move destination must not exist: %v", statErr)
		}
		gotSrc, err := os.ReadFile(filepath.Join(dir, "src.go"))
		testutil.FailErr(t, "read intact src.go", err)
		if string(gotSrc) != cleanGoFixture {
			t.Fatalf("refused move altered source: %q", gotSrc)
		}
	})

	t.Run("modified-bytes move onto existing clean destination sets mutation_new_path false", func(t *testing.T) {
		dir := t.TempDir()
		testutil.FailErr(t, "seed src.go", os.WriteFile(filepath.Join(dir, "src.go"), []byte(cleanGoFixture), 0o644))
		testutil.FailErr(t, "seed dst.go", os.WriteFile(filepath.Join(dir, "dst.go"), []byte(cleanGoFixture), 0o644))
		overlay, _, _, _ := newCT11PythonHarness(t, dir, "python")

		f, errno := overlay.Open(context.Background(), pythonruntime.OpenRequest{
			Path:  "src.go",
			Flags: pythonruntime.OpenRead | pythonruntime.OpenWrite | pythonruntime.OpenTruncate,
		})
		if errno != pythonruntime.ErrnoSuccess {
			t.Fatalf("open src.go: %v", errno)
		}
		_, _ = f.Write([]byte("package p\nfunc Broken( {\n"))
		_ = f.Close()
		if rerr := overlay.Rename(context.Background(), "src.go", "dst.go"); rerr != pythonruntime.ErrnoSuccess {
			t.Fatalf("rename: %v", rerr)
		}

		_, err := overlay.Settle(context.Background(), true)
		var reject *toolrejection.ToolReject
		if !errors.As(err, &reject) || reject.Code != policycode.MutationBrokeParse {
			t.Fatalf("err = %v, want MUTATION_BROKE_PARSE", err)
		}
		if reject.Data["mutation_new_path"] != false || reject.Data["syntax_transition"] != string(syntaxhealth.TransitionBrokeClean) {
			t.Fatalf("unexpected existing-dst move reject: %+v", reject.Data)
		}
		gotSrc, err := os.ReadFile(filepath.Join(dir, "src.go"))
		testutil.FailErr(t, "read src.go", err)
		gotDst, err := os.ReadFile(filepath.Join(dir, "dst.go"))
		testutil.FailErr(t, "read dst.go", err)
		if string(gotSrc) != cleanGoFixture || string(gotDst) != cleanGoFixture {
			t.Fatalf("refused move altered disk: src=%q dst=%q", gotSrc, gotDst)
		}
	})

	t.Run("unchanged-byte move of broken file retains existing semantics", func(t *testing.T) {
		dir := t.TempDir()
		broken := "package p\nfunc Broken( {\n"
		testutil.FailErr(t, "seed broken.go", os.WriteFile(filepath.Join(dir, "broken.go"), []byte(broken), 0o644))
		overlay, _, _, _ := newCT11PythonHarness(t, dir, "python")

		if rerr := overlay.Rename(context.Background(), "broken.go", "moved.go"); rerr != pythonruntime.ErrnoSuccess {
			t.Fatalf("rename: %v", rerr)
		}
		report, err := overlay.Settle(context.Background(), true)
		testutil.FailErr(t, "unchanged-byte move should succeed", err)
		if len(report.Published) != 1 || report.Published[0].Operation != "move" {
			t.Fatalf("unexpected move report: %+v", report.Published)
		}
		got, err := os.ReadFile(filepath.Join(dir, "moved.go"))
		testutil.FailErr(t, "read moved.go", err)
		if string(got) != broken {
			t.Fatalf("moved bytes = %q, want %q", got, broken)
		}
	})
}

func TestCT11DeletesScratchAndNonEditableBypass(t *testing.T) {
	t.Run("delete of broken file retains existing semantics", func(t *testing.T) {
		dir := t.TempDir()
		testutil.FailErr(t, "seed broken.go", os.WriteFile(filepath.Join(dir, "broken.go"), []byte("package p\nfunc Broken( {\n"), 0o644))
		overlay, _, _, _ := newCT11PythonHarness(t, dir, "python")

		if uerr := overlay.Unlink(context.Background(), "broken.go"); uerr != pythonruntime.ErrnoSuccess {
			t.Fatalf("unlink: %v", uerr)
		}
		report, err := overlay.Settle(context.Background(), true)
		testutil.FailErr(t, "delete broken file should succeed", err)
		if len(report.Published) != 1 || report.Published[0].Operation != "delete" {
			t.Fatalf("unexpected delete report: %+v", report.Published)
		}
	})

	t.Run("scratch writes skip source syntax health", func(t *testing.T) {
		srcDir := t.TempDir()
		scratchDir := t.TempDir()
		recLedger := &recordingPythonLedger{fakeSourceLedger: &fakeSourceLedger{}}
		tctx := provenanceCtx(srcDir, recLedger.fakeSourceLedger)
		tctx.Host.SessionScratchDir = scratchDir

		roots := []pythondocuments.HostRootConfig{
			{ID: "r1", Dir: srcDir},
			{ID: projectroot.VirtualScratchLabel, Dir: scratchDir},
		}
		door := NewPythonMutationDoor(tctx, roots).WithOperation("python")
		store := pythondocuments.NewHostDocumentStore(roots, nil, door)
		overlay := pythondocuments.NewOverlayAdapter(pythondocuments.OverlayConfig{
			ExecutionID: "exec-ct11-scratch",
			Store:       store,
			Roots: []pythondocuments.RootSpec{
				{ID: "r1", Label: "workspace", Default: true},
				{ID: projectroot.VirtualScratchLabel, Label: projectroot.VirtualScratchLabel, GuestPath: "/scratch"},
			},
		})

		broken := "package p\nfunc Broken( {\n"
		f, errno := overlay.Open(context.Background(), pythonruntime.OpenRequest{
			Path:  "/scratch/draft.go",
			Flags: pythonruntime.OpenWrite | pythonruntime.OpenCreate | pythonruntime.OpenTruncate,
		})
		if errno != pythonruntime.ErrnoSuccess {
			t.Fatalf("open scratch file: %v", errno)
		}
		_, _ = f.Write([]byte(broken))
		_ = f.Close()

		report, err := overlay.Settle(context.Background(), true)
		testutil.FailErr(t, "scratch write should bypass syntax health", err)
		if len(report.Published) != 1 {
			t.Fatalf("expected 1 scratch publication, got %+v", report.Published)
		}
		got, err := os.ReadFile(filepath.Join(scratchDir, "draft.go"))
		testutil.FailErr(t, "read scratch draft.go", err)
		if string(got) != broken {
			t.Fatalf("scratch bytes = %q, want %q", got, broken)
		}
	})

	t.Run("oversized and binary writes retain native parser size and encoding behavior", func(t *testing.T) {
		dir := t.TempDir()
		overlay, _, _, _ := newCT11PythonHarness(t, dir, "python")

		// Binary payload with NUL byte to a .go path bypasses text syntax parsing.
		binaryPayload := []byte("package p\nfunc (\x00\x01\x02")
		f, errno := overlay.Open(context.Background(), pythonruntime.OpenRequest{
			Path:  "bin.go",
			Flags: pythonruntime.OpenWrite | pythonruntime.OpenCreate | pythonruntime.OpenTruncate,
		})
		if errno != pythonruntime.ErrnoSuccess {
			t.Fatalf("open bin.go: %v", errno)
		}
		_, _ = f.Write(binaryPayload)
		_ = f.Close()
		if _, err := overlay.Settle(context.Background(), true); err != nil {
			t.Fatalf("binary write should retain native binary bypass, got %v", err)
		}

		// Oversized (> MaxMutationBytes) payload bypasses text syntax parsing.
		oversized := append([]byte("package p\nfunc Broken( {\n"), make([]byte, readcaps.MaxMutationBytes+64)...)
		for i := 25; i < len(oversized); i++ {
			oversized[i] = ' '
		}
		if err := ValidateSourcePublicationSyntax(context.Background(), "python", "huge.go", true, nil, false, oversized); err != nil {
			t.Fatalf("oversized write should retain native size bypass, got %v", err)
		}
	})
}

func TestCT11PartialSettlementOrderAndConflictAndUnavailablePrior(t *testing.T) {
	t.Run("stable settlement order commits earlier and halts before later files", func(t *testing.T) {
		dir := t.TempDir()
		overlay, tctx, _, _ := newCT11PythonHarness(t, dir, "python")

		writeOverlay := func(rel, content string) {
			f, errno := overlay.Open(context.Background(), pythonruntime.OpenRequest{
				Path:  rel,
				Flags: pythonruntime.OpenWrite | pythonruntime.OpenCreate | pythonruntime.OpenTruncate,
			})
			if errno != pythonruntime.ErrnoSuccess {
				t.Fatalf("open %s: %v", rel, errno)
			}
			_, _ = f.Write([]byte(content))
			_ = f.Close()
		}
		writeOverlay("first.go", cleanGoFixture)
		writeOverlay("second.go", "package p\nfunc Broken( {\n")
		writeOverlay("third.go", cleanGoFixture)

		report, err := overlay.Settle(context.Background(), true)
		var reject *toolrejection.ToolReject
		if !errors.As(err, &reject) || reject.Code != policycode.MutationBrokeParse {
			t.Fatalf("err = %v, want MUTATION_BROKE_PARSE", err)
		}
		if reject.Data["path"] != "second.go" {
			t.Fatalf("reject path = %v, want second.go", reject.Data["path"])
		}
		if report.CleanCompletion || len(report.Published) != 1 || report.Published[0].Target.RelPath != "first.go" {
			t.Fatalf("unexpected partial settlement report: %+v", report)
		}
		if len(tctx.Effects.Out.FileEdits) != 1 || tctx.Effects.Out.FileEdits[0].Path != "first.go" {
			t.Fatalf("FileEdits should contain only committed first.go: %+v", tctx.Effects.Out.FileEdits)
		}
		if _, err := os.Stat(filepath.Join(dir, "first.go")); err != nil {
			t.Fatalf("first.go should stay published: %v", err)
		}
		if _, err := os.Stat(filepath.Join(dir, "second.go")); !os.IsNotExist(err) {
			t.Fatalf("second.go must not commit: %v", err)
		}
		if _, err := os.Stat(filepath.Join(dir, "third.go")); !os.IsNotExist(err) {
			t.Fatalf("third.go must not be attempted: %v", err)
		}
	})

	t.Run("conflict racing commit reports revision conflict instead of syntax error", func(t *testing.T) {
		dir := t.TempDir()
		testutil.FailErr(t, "seed race.go", os.WriteFile(filepath.Join(dir, "race.go"), []byte(cleanGoFixture), 0o644))
		overlay, _, _, _ := newCT11PythonHarness(t, dir, "python")

		f, errno := overlay.Open(context.Background(), pythonruntime.OpenRequest{
			Path:  "race.go",
			Flags: pythonruntime.OpenRead | pythonruntime.OpenWrite | pythonruntime.OpenTruncate,
		})
		if errno != pythonruntime.ErrnoSuccess {
			t.Fatalf("open race.go: %v", errno)
		}
		_, _ = f.Write([]byte("package p\nfunc Broken( {\n"))
		_ = f.Close()

		// Concurrent edit races before settlement.
		raced := strings.Replace(cleanGoFixture, "return 1", "return 555", 1)
		testutil.FailErr(t, "external race edit", os.WriteFile(filepath.Join(dir, "race.go"), []byte(raced), 0o644))

		report, err := overlay.Settle(context.Background(), true)
		var conflictErr *pythondocuments.RevisionConflictError
		if !errors.As(err, &conflictErr) {
			t.Fatalf("err = %v, want RevisionConflictError", err)
		}
		if len(report.Conflicts) != 1 || report.Conflicts[0].Target.RelPath != "race.go" {
			t.Fatalf("expected 1 conflict on race.go, got %+v", report.Conflicts)
		}
		got, err := os.ReadFile(filepath.Join(dir, "race.go"))
		testutil.FailErr(t, "read raced file", err)
		if string(got) != raced {
			t.Fatalf("raced disk bytes overwritten: %q", got)
		}
	})

	t.Run("unavailable prior file is never treated as a new file", func(t *testing.T) {
		// Case 1: Pinned existing file deleted externally before settlement -> RevisionConflictError, not new file.
		dir := t.TempDir()
		testutil.FailErr(t, "seed gone.go", os.WriteFile(filepath.Join(dir, "gone.go"), []byte(cleanGoFixture), 0o644))
		overlay, _, _, _ := newCT11PythonHarness(t, dir, "python")

		f, errno := overlay.Open(context.Background(), pythonruntime.OpenRequest{
			Path:  "gone.go",
			Flags: pythonruntime.OpenRead | pythonruntime.OpenWrite | pythonruntime.OpenTruncate,
		})
		if errno != pythonruntime.ErrnoSuccess {
			t.Fatalf("open gone.go: %v", errno)
		}
		_, _ = f.Write([]byte("package p\nfunc Broken( {\n"))
		_ = f.Close()

		testutil.FailErr(t, "remove gone.go externally", os.Remove(filepath.Join(dir, "gone.go")))
		report, err := overlay.Settle(context.Background(), true)
		var conflictErr *pythondocuments.RevisionConflictError
		if !errors.As(err, &conflictErr) || len(report.Conflicts) != 1 || report.Conflicts[0].ActualRevision != "absent" {
			t.Fatalf("expected absent RevisionConflictError, got err=%v report=%+v", err, report)
		}

		// Case 2: Direct evaluator with existing prior unavailable must report mutation_new_path=false.
		err = ValidateSourcePublicationSyntax(context.Background(), "python", "existing.go", false, nil, false, []byte("package p\nfunc Broken( {\n"))
		var reject *toolrejection.ToolReject
		if !errors.As(err, &reject) || reject.Code != policycode.MutationBrokeParse {
			t.Fatalf("err = %v, want MUTATION_BROKE_PARSE", err)
		}
		if reject.Data["mutation_new_path"] != false {
			t.Fatalf("unavailable prior file was misclassified as new: %+v", reject.Data)
		}
	})
}
