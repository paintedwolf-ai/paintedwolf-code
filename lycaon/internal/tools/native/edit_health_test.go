package native

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolrejection"
	nativefixture "github.com/lycaon/lycaon/internal/tools/native/internal/testfixture"
)

const cleanGoFixture = "package p\n\nfunc A() int {\n\treturn 1\n}\n\nfunc B() int {\n\treturn 2\n}\n"

// A splice that breaks a clean baseline is rejected and not applied.
func TestMutationHealthFlagsRegression(t *testing.T) {
	tmpDir := t.TempDir()
	testutil.FailErr(t, "write", os.WriteFile(filepath.Join(tmpDir, "a.go"), []byte(cleanGoFixture), 0o644))
	tool := &WriteTool{Boundary: nativefixture.Boundary(t)}
	_, err := tool.Apply(context.Background(), WriteInput{Path: "a.go", Content: strings.Replace(cleanGoFixture, "return 1", "return (1", 1)}, nativefixture.Context(tmpDir))
	var reject *toolrejection.ToolReject
	if err == nil || !errors.As(err, &reject) || reject.Code != policycode.MutationBrokeParse {
		t.Fatalf("err = %v want MUTATION_BROKE_PARSE", err)
	}
	if reject.Data["mutation_new_path"] != false {
		t.Fatalf("existing path reported as new: %+v", reject.Data)
	}
	got, err := os.ReadFile(filepath.Join(tmpDir, "a.go"))
	testutil.FailErr(t, "read", err)
	if string(got) != cleanGoFixture {
		t.Fatalf("broken splice must not be applied: %q", got)
	}
}

// Editing an already-broken file must strictly reduce syntax burden.
func TestMutationHealthRejectsNonImprovingBrokenEdit(t *testing.T) {
	tmpDir := t.TempDir()
	broken := "package p\n\nfunc A( {\n\treturn 1\n}\n"
	testutil.FailErr(t, "write", os.WriteFile(filepath.Join(tmpDir, "a.go"), []byte(broken), 0o644))
	tool := &WriteTool{Boundary: nativefixture.Boundary(t)}
	_, err := tool.Apply(context.Background(), WriteInput{Path: "a.go", Content: strings.Replace(broken, "return 1", "return 2", 1)}, nativefixture.Context(tmpDir))
	var reject *toolrejection.ToolReject
	if err == nil || !errors.As(err, &reject) || reject.Code != policycode.MutationRepairNotImproved {
		t.Fatalf("err = %v want MUTATION_REPAIR_NOT_IMPROVED", err)
	}
	if reject.Data["mutation_new_path"] != false {
		t.Fatalf("existing broken path reported as new: %+v", reject.Data)
	}
	got, err := os.ReadFile(filepath.Join(tmpDir, "a.go"))
	testutil.FailErr(t, "read preserved broken file", err)
	if string(got) != broken {
		t.Fatalf("non-improving broken edit modified file: %q", got)
	}
}

func TestMutationHealthAllowsImprovingBrokenEdit(t *testing.T) {
	tmpDir := t.TempDir()
	broken := "package p\n\nfunc A( {\n\treturn 1\n}\n\nfunc B( {\n\treturn 2\n}\n"
	testutil.FailErr(t, "write", os.WriteFile(filepath.Join(tmpDir, "a.go"), []byte(broken), 0o644))
	tool := &WriteTool{Boundary: nativefixture.Boundary(t)}

	// Partial repair: fixes one syntax error while another remains.
	partial := strings.Replace(broken, "func A( {", "func A() {", 1)
	out, err := tool.Apply(context.Background(), WriteInput{Path: "a.go", Content: partial}, nativefixture.Context(tmpDir))
	testutil.FailErr(t, "partial repair", err)
	if !out.Accepted || !out.Saved || out.PublicationError != nil || out.ResultBytes != len(partial) {
		t.Fatalf("partial repair result = %+v", out)
	}
	got, err := os.ReadFile(filepath.Join(tmpDir, "a.go"))
	testutil.FailErr(t, "read partial repair", err)
	if string(got) != partial {
		t.Fatalf("partial repair disk bytes = %q, want %q", got, partial)
	}

	// Complete repair: resolves the remaining syntax error.
	fixed := strings.Replace(partial, "func B( {", "func B() {", 1)
	out, err = tool.Apply(context.Background(), WriteInput{Path: "a.go", Content: fixed}, nativefixture.Context(tmpDir))
	testutil.FailErr(t, "complete repair", err)
	if !out.Accepted || !out.Saved || out.PublicationError != nil || out.ResultBytes != len(fixed) {
		t.Fatalf("complete repair result = %+v", out)
	}
	got, err = os.ReadFile(filepath.Join(tmpDir, "a.go"))
	testutil.FailErr(t, "read complete repair", err)
	if string(got) != fixed {
		t.Fatalf("complete repair disk bytes = %q, want %q", got, fixed)
	}
}

func TestMutationHealthRejectsBrokenNewFile(t *testing.T) {
	tmpDir := t.TempDir()
	tool := &WriteTool{Boundary: nativefixture.Boundary(t)}
	_, err := tool.Apply(context.Background(), WriteInput{Path: "new.py", Content: "def broken(:\n    pass\n"}, nativefixture.Context(tmpDir))
	var reject *toolrejection.ToolReject
	if err == nil || !errors.As(err, &reject) || reject.Code != policycode.MutationBrokeParse {
		t.Fatalf("err = %v want MUTATION_BROKE_PARSE", err)
	}
	if reject.Data["mutation_new_path"] != true {
		t.Fatalf("missing new-path observation: %+v", reject.Data)
	}
	if _, statErr := os.Stat(filepath.Join(tmpDir, "new.py")); !os.IsNotExist(statErr) {
		t.Fatalf("broken new file was applied: %v", statErr)
	}
}

func TestMutationHealthPythonRejectIncludesSourceDiagnostic(t *testing.T) {
	tmpDir := t.TempDir()
	seed := "\"\"\"module\"\"\"\n\ndef run():\n    try:\n        work()\n    except Exception:\n        recover()\n"
	testutil.FailErr(t, "write", os.WriteFile(filepath.Join(tmpDir, "pipeline.py"), []byte(seed), 0o644))
	tool := &WriteTool{Boundary: nativefixture.Boundary(t)}
	_, err := tool.Apply(context.Background(), WriteInput{Path: "pipeline.py", Content: strings.Replace(seed, "    except Exception:\n        recover()", "    cleanup()", 1)}, nativefixture.Context(tmpDir))
	var reject *toolrejection.ToolReject
	if err == nil || !errors.As(err, &reject) || reject.Code != policycode.MutationBrokeParse {
		t.Fatalf("err = %v want MUTATION_BROKE_PARSE", err)
	}
	diagnostic, ok := reject.Data["syntax_diagnostic"].(map[string]any)
	if !ok || diagnostic["row"].(int) <= 1 || reject.Data["parse_language"] != "python" {
		t.Fatalf("Python source diagnostic missing: %+v", reject.Data)
	}
	if parseError, _ := reject.Data["parse_error"].(string); parseError == "" || strings.Contains(parseError, "line 1") {
		t.Fatalf("parse_error = %q, want localized seam fault", parseError)
	}
	got, readErr := os.ReadFile(filepath.Join(tmpDir, "pipeline.py"))
	testutil.FailErr(t, "read", readErr)
	if string(got) != seed {
		t.Fatalf("rejected Python mutation changed file: %q", got)
	}
}

// A clean edit on a clean file reports the change and no health warning.
func TestMutationHealthSilentOnCleanEdit(t *testing.T) {
	tmpDir := t.TempDir()
	testutil.FailErr(t, "write", os.WriteFile(filepath.Join(tmpDir, "a.go"), []byte(cleanGoFixture), 0o644))
	tool := &WriteTool{Boundary: nativefixture.Boundary(t)}
	want := strings.Replace(cleanGoFixture, "return 1", "return 42", 1)
	out, err := tool.Apply(context.Background(), WriteInput{Path: "a.go", Content: want}, nativefixture.Context(tmpDir))
	testutil.FailErr(t, "replace_lines", err)
	if !out.Accepted || !out.Saved || out.PublicationError != nil || out.ResultBytes != len(want) {
		t.Fatalf("clean edit result = %+v", out)
	}
	if out.Note != mutationContext(cleanGoFixture, want) {
		t.Fatalf("clean edit should report only the accepted change, got:\n%s", out.Note)
	}
	got, err := os.ReadFile(filepath.Join(tmpDir, "a.go"))
	testutil.FailErr(t, "read clean edit", err)
	if string(got) != want {
		t.Fatalf("clean edit disk bytes = %q, want %q", got, want)
	}
}

// Non-grammar files (no parser) make no health claim.
func TestMutationHealthSilentForNonCode(t *testing.T) {
	tmpDir := t.TempDir()
	seed := "one\ntwo\nthree\n"
	testutil.FailErr(t, "write", os.WriteFile(filepath.Join(tmpDir, "notes.txt"), []byte(seed), 0o644))
	tool := &WriteTool{Boundary: nativefixture.Boundary(t)}
	want := "one\nTWO ((\nthree\n"
	out, err := tool.Apply(context.Background(), WriteInput{Path: "notes.txt", Content: want}, nativefixture.Context(tmpDir))
	testutil.FailErr(t, "replace_lines", err)
	if !out.Accepted || !out.Saved || out.PublicationError != nil || out.ResultBytes != len(want) {
		t.Fatalf("non-code write result = %+v", out)
	}
	if out.Note != mutationContext(seed, want) {
		t.Fatalf("text file should report only the accepted change, got:\n%s", out.Note)
	}
	got, err := os.ReadFile(filepath.Join(tmpDir, "notes.txt"))
	testutil.FailErr(t, "read non-code write", err)
	if string(got) != want {
		t.Fatalf("non-code disk bytes = %q, want %q", got, want)
	}
}

func TestWriteGoWithoutFinalNewlinePreservesSourceAndParseGuard(t *testing.T) {
	for _, fixture := range []string{"embed.go", "models.go"} {
		t.Run(fixture, func(t *testing.T) {
			source, err := os.ReadFile(filepath.Join("..", "..", "syntaxhealth", "testdata", "go-eof", fixture))
			testutil.FailErr(t, "load rejected session payload", err)
			if len(source) == 0 || source[len(source)-1] == '\n' {
				t.Fatal("regression fixture must omit the final newline")
			}
			root := t.TempDir()
			tool := &WriteTool{Boundary: nativefixture.Boundary(t)}
			_, err = tool.Apply(t.Context(), WriteInput{Path: fixture, Content: string(source)}, nativefixture.Context(root))
			testutil.FailErr(t, "write valid Go source", err)
			got, err := os.ReadFile(filepath.Join(root, fixture))
			testutil.FailErr(t, "read landed source", err)
			if string(got) != string(source) {
				t.Fatal("write changed the source bytes")
			}
			_, err = tool.Apply(t.Context(), WriteInput{Path: fixture, Content: "package p\ntype Broken struct {"}, nativefixture.Context(root))
			var reject *toolrejection.ToolReject
			if !errors.As(err, &reject) || reject.Code != policycode.MutationBrokeParse {
				t.Fatalf("invalid source rejection = %v", err)
			}
			got, err = os.ReadFile(filepath.Join(root, fixture))
			testutil.FailErr(t, "read preserved source", err)
			if string(got) != string(source) {
				t.Fatal("rejected overwrite changed valid source")
			}
		})
	}
}

func TestWritePythonShortStringRejectsBeforeMutation(t *testing.T) {
	for _, existing := range []bool{false, true} {
		name := "new"
		if existing {
			name = "existing"
		}
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			path := filepath.Join(root, "app.py")
			original := "print('ready')\n"
			if existing {
				testutil.FailErr(t, "seed valid Python", os.WriteFile(path, []byte(original), 0600))
			}
			tool := &WriteTool{Boundary: nativefixture.Boundary(t)}
			_, err := tool.Apply(t.Context(), WriteInput{Path: "app.py", Content: "print(f\"Words: {words}\nCharacters: {chars}\")\n"}, nativefixture.Context(root))
			var reject *toolrejection.ToolReject
			if !errors.As(err, &reject) || reject.Code != policycode.MutationBrokeParse {
				t.Fatalf("invalid Python rejection = %v", err)
			}
			got, err := os.ReadFile(path)
			if existing {
				testutil.FailErr(t, "read preserved Python", err)
				if string(got) != original {
					t.Fatalf("rejected write changed source: %q", got)
				}
			} else if !os.IsNotExist(err) {
				t.Fatalf("rejected new file exists: %q, err=%v", got, err)
			}
		})
	}
}

func TestHTMLTextAmpersandWriteGate(t *testing.T) {
	root := t.TempDir()
	tool := &WriteTool{Boundary: nativefixture.Boundary(t)}
	name := "index.html"
	body := func(text string) string { return "<!doctype html><html><body><p>" + text + "</p></body></html>\n" }
	var previous string
	for _, tc := range []struct {
		content string
		valid   bool
	}{
		{body("Fish & chips"), true}, {body("One &amp; two"), true}, {body("One & two & three"), true},
		{body("One & two") + "<p class=\"broken>", false},
	} {
		_, err := tool.Apply(t.Context(), WriteInput{Path: name, Content: tc.content}, nativefixture.Context(root))
		if tc.valid {
			if err != nil {
				t.Fatalf("valid write: %v", err)
			}
			previous = tc.content
		} else {
			var reject *toolrejection.ToolReject
			if !errors.As(err, &reject) || reject.Code != policycode.MutationBrokeParse {
				t.Fatalf("malformed write: %v", err)
			}
		}
		got, err := os.ReadFile(filepath.Join(root, name))
		if err != nil || string(got) != previous {
			t.Fatalf("stored bytes %q, err=%v", got, err)
		}
	}
}
