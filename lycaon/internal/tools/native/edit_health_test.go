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
	_, err := tool.Run(context.Background(), map[string]any{
		"path": "a.go", "content": strings.Replace(cleanGoFixture, "return 1", "return (1", 1),
	}, nativefixture.Context(tmpDir))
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
	_, err := tool.Run(context.Background(), map[string]any{
		"path": "a.go", "content": strings.Replace(broken, "return 1", "return 2", 1),
	}, nativefixture.Context(tmpDir))
	var reject *toolrejection.ToolReject
	if err == nil || !errors.As(err, &reject) || reject.Code != policycode.MutationRepairNotImproved {
		t.Fatalf("err = %v want MUTATION_REPAIR_NOT_IMPROVED", err)
	}
}

func TestMutationHealthAllowsImprovingBrokenEdit(t *testing.T) {
	tmpDir := t.TempDir()
	broken := "package p\n\nfunc A( {\n\treturn 1\n}\n"
	testutil.FailErr(t, "write", os.WriteFile(filepath.Join(tmpDir, "a.go"), []byte(broken), 0o644))
	tool := &WriteTool{Boundary: nativefixture.Boundary(t)}
	_, err := tool.Run(context.Background(), map[string]any{
		"path": "a.go", "content": strings.Replace(broken, "func A( {", "func A() {", 1),
	}, nativefixture.Context(tmpDir))
	testutil.FailErr(t, "replace_lines", err)
}

func TestMutationHealthRejectsBrokenNewFile(t *testing.T) {
	tmpDir := t.TempDir()
	tool := &WriteTool{Boundary: nativefixture.Boundary(t)}
	_, err := tool.Run(context.Background(), map[string]any{
		"path": "new.py", "content": "def broken(:\n    pass\n",
	}, nativefixture.Context(tmpDir))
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
	_, err := tool.Run(context.Background(), map[string]any{
		"path": "pipeline.py", "content": strings.Replace(seed, "    except Exception:\n        recover()", "    cleanup()", 1),
	}, nativefixture.Context(tmpDir))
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

// A clean edit on a clean file stays quiet.
func TestMutationHealthSilentOnCleanEdit(t *testing.T) {
	tmpDir := t.TempDir()
	testutil.FailErr(t, "write", os.WriteFile(filepath.Join(tmpDir, "a.go"), []byte(cleanGoFixture), 0o644))
	tool := &WriteTool{Boundary: nativefixture.Boundary(t)}
	out, err := tool.Run(context.Background(), map[string]any{
		"path": "a.go", "content": strings.Replace(cleanGoFixture, "return 1", "return 42", 1),
	}, nativefixture.Context(tmpDir))
	testutil.FailErr(t, "replace_lines", err)
	if strings.Contains(out, "⚠") {
		t.Fatalf("clean edit should not warn, got:\n%s", out)
	}
}

// Non-grammar files (no parser) make no health claim.
func TestMutationHealthSilentForNonCode(t *testing.T) {
	tmpDir := t.TempDir()
	testutil.FailErr(t, "write", os.WriteFile(filepath.Join(tmpDir, "notes.txt"), []byte("one\ntwo\nthree\n"), 0o644))
	tool := &WriteTool{Boundary: nativefixture.Boundary(t)}
	out, err := tool.Run(context.Background(), map[string]any{
		"path": "notes.txt", "content": "one\nTWO ((\nthree\n",
	}, nativefixture.Context(tmpDir))
	testutil.FailErr(t, "replace_lines", err)
	if strings.Contains(out, "⚠") {
		t.Fatalf("text file should not warn, got:\n%s", out)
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
			_, err = tool.Run(t.Context(), map[string]any{"path": fixture, "content": string(source)}, nativefixture.Context(root))
			testutil.FailErr(t, "write valid Go source", err)
			got, err := os.ReadFile(filepath.Join(root, fixture))
			testutil.FailErr(t, "read landed source", err)
			if string(got) != string(source) {
				t.Fatal("write changed the source bytes")
			}
			_, err = tool.Run(t.Context(), map[string]any{"path": fixture, "content": "package p\ntype Broken struct {"}, nativefixture.Context(root))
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
			_, err := tool.Run(t.Context(), map[string]any{
				"path": "app.py", "content": "print(f\"Words: {words}\nCharacters: {chars}\")\n",
			}, nativefixture.Context(root))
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
		_, err := tool.Run(t.Context(), map[string]any{"path": name, "content": tc.content}, nativefixture.Context(root))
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
