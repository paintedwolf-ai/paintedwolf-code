package native

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	nativefixture "github.com/lycaon/lycaon/internal/tools/native/internal/testfixture"
)

func TestCopyToolCopiesFile(t *testing.T) {
	tmpDir := t.TempDir()
	src := filepath.Join(tmpDir, "fixtures", "a.json")
	if err := os.MkdirAll(filepath.Dir(src), 0o755); err != nil {
		testutil.FailErr(t, "mkdir fixtures", err)
	}
	if err := os.WriteFile(src, []byte(`{"ok":true}`), 0o644); err != nil {
		testutil.FailErr(t, "write src", err)
	}
	tool := &CopyTool{Boundary: nativefixture.Boundary(t)}
	out, err := tool.Run(context.Background(), map[string]any{
		"copies": []any{
			map[string]any{"from": "fixtures/a.json", "to": "internal/testdata/a.json"},
		},
	}, nativefixture.Context(tmpDir))
	testutil.FailErr(t, "copy file", err)
	dst := filepath.Join(tmpDir, "internal", "testdata", "a.json")
	data, err := os.ReadFile(dst)
	testutil.FailErr(t, "read dst", err)
	if string(data) != `{"ok":true}` {
		t.Fatalf("dst content = %q", data)
	}
	if !strings.Contains(out, `"bytes":`) {
		t.Fatalf("out = %q", out)
	}
}

func TestCopyToolRequiresCanonicalPairFields(t *testing.T) {
	tmpDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(tmpDir, "src.txt"), []byte("x"), 0o644); err != nil {
		testutil.FailErr(t, "write src", err)
	}
	tool := &CopyTool{Boundary: nativefixture.Boundary(t)}
	_, err := tool.Run(context.Background(), map[string]any{
		"copies": []any{
			map[string]any{"source": "src.txt", "destination": "dst.txt"},
		},
	}, nativefixture.Context(tmpDir))
	if err == nil || !strings.Contains(err.Error(), "need from and to") {
		t.Fatalf("alternate fields error = %v, want canonical field requirement", err)
	}
	if _, statErr := os.Stat(filepath.Join(tmpDir, "dst.txt")); !os.IsNotExist(statErr) {
		t.Fatalf("alternate fields created destination: %v", statErr)
	}
}

func TestCopyToolRejectsDirectory(t *testing.T) {
	tmpDir := t.TempDir()
	if err := os.Mkdir(filepath.Join(tmpDir, "pkg"), 0o755); err != nil {
		testutil.FailErr(t, "mkdir", err)
	}
	tool := &CopyTool{Boundary: nativefixture.Boundary(t)}
	_, err := tool.Run(context.Background(), map[string]any{
		"copies": []any{
			map[string]any{"from": "pkg", "to": "pkg-copy"},
		},
	}, nativefixture.Context(tmpDir))
	var reject *toolrejection.ToolReject
	if !errors.As(err, &reject) || reject.Code != policycode.CopyIsDirectory {
		t.Fatalf("err = %v want COPY_IS_DIRECTORY", err)
	}
}

func TestCopyToolRejectsSizeExceeded(t *testing.T) {
	tmpDir := t.TempDir()
	payload := strings.Repeat("x", 100)
	if err := os.WriteFile(filepath.Join(tmpDir, "big.txt"), []byte(payload), 0o644); err != nil {
		testutil.FailErr(t, "write file", err)
	}
	tool := &CopyTool{Boundary: nativefixture.Boundary(t)}
	_, err := tool.Run(context.Background(), map[string]any{
		"copies": []any{
			map[string]any{"from": "big.txt", "to": "copy.txt"},
		},
		"max_file_bytes": 50,
	}, nativefixture.Context(tmpDir))
	var reject *toolrejection.ToolReject
	if !errors.As(err, &reject) || reject.Code != policycode.CopySizeExceeded {
		t.Fatalf("err = %v want COPY_SIZE_EXCEEDED", err)
	}
	if _, err := os.Lstat(filepath.Join(tmpDir, "copy.txt")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("refused copy created its destination (%v)", err)
	}
}

func TestCopyToolRejectsBulk(t *testing.T) {
	tmpDir := t.TempDir()
	copies := make([]any, 11)
	for i := range copies {
		copies[i] = map[string]any{"from": "a.txt", "to": "b.txt"}
	}
	tool := &CopyTool{Boundary: nativefixture.Boundary(t)}
	_, err := tool.Run(context.Background(), map[string]any{"copies": copies}, nativefixture.Context(tmpDir))
	var reject *toolrejection.ToolReject
	if !errors.As(err, &reject) || reject.Code != policycode.CopyBulkDenied {
		t.Fatalf("err = %v want COPY_BULK_DENIED", err)
	}
}

func TestCopyToolRejectsGitPath(t *testing.T) {
	tmpDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(tmpDir, ".git"), 0o755); err != nil {
		testutil.FailErr(t, "mkdir .git", err)
	}
	if err := os.WriteFile(filepath.Join(tmpDir, ".git", "config"), []byte("x"), 0o644); err != nil {
		testutil.FailErr(t, "write config", err)
	}
	tool := &CopyTool{Boundary: nativefixture.Boundary(t)}
	_, err := tool.Run(context.Background(), map[string]any{
		"copies": []any{
			map[string]any{"from": ".git/config", "to": "config-copy"},
		},
	}, nativefixture.Context(tmpDir))
	var reject *toolrejection.ToolReject
	if !errors.As(err, &reject) || reject.Code != policycode.GitInternalsWriteDenied {
		t.Fatalf("err = %v want GIT_INTERNALS_WRITE_DENIED", err)
	}
}

type failingOutputViewRepairer struct{ err error }

func (f failingOutputViewRepairer) VerifyAndRepairView(context.Context, string, string, string) error {
	return f.err
}

func (f failingOutputViewRepairer) HoldSessionFiles(context.Context, string, string) (func(), error) {
	return func() {}, f.err
}

func (f failingOutputViewRepairer) EnsureSessionViews(context.Context, string, string) error {
	return f.err
}

// Every copy entry point refuses each unreadable source class with that
// source's own code before any destination is created.
func TestCopyRefusesUnreadableSourcesBeforeAnyDestination(t *testing.T) {
	sources := []struct {
		from string
		code policycode.Code
	}{
		{from: "@output/prog.stdout", code: policycode.CommandOutputReadUnavailable},
		{from: ".git/config", code: policycode.GitInternalsWriteDenied},
	}
	entries := map[string]func(tool *CopyTool, tc tools.ToolContext, pair FilePair) error{
		"run": func(tool *CopyTool, tc tools.ToolContext, pair FilePair) error {
			_, err := tool.Run(context.Background(), map[string]any{
				"copies": []any{map[string]any{"from": pair.From, "to": pair.To}},
			}, tc)
			return err
		},
		"page": func(tool *CopyTool, tc tools.ToolContext, pair FilePair) error {
			op, err := tool.Begin(CopyInput{Pairs: []FilePair{pair}}, nil)
			if err != nil {
				return err
			}
			defer op.Close()
			page, err := newCopyPage(context.Background(), tc, op, &CopyResult{})
			if err != nil {
				return err
			}
			defer page.Close()
			return page.Add(pair, defaultCopyMaxBytes)
		},
	}
	for entry, run := range entries {
		for _, src := range sources {
			for _, to := range []string{"@scratch/copy.txt", "copy.txt"} {
				tmpDir, outputDir, scratchDir := t.TempDir(), t.TempDir(), t.TempDir()
				testutil.FailErr(t, "write output file", os.WriteFile(filepath.Join(outputDir, "prog.stdout"), []byte("payload\n"), 0o600))
				testutil.FailErr(t, "mkdir .git", os.MkdirAll(filepath.Join(tmpDir, ".git"), 0o755))
				testutil.FailErr(t, "write .git/config", os.WriteFile(filepath.Join(tmpDir, ".git", "config"), []byte("x"), 0o644))
				tc := nativefixture.Context(tmpDir)
				tc.Host.SessionOutputDir = outputDir
				tc.Host.SessionScratchDir = scratchDir
				tc.Host.SessionOutputViews = failingOutputViewRepairer{err: errors.New("view digest mismatch")}

				err := run(&CopyTool{Boundary: nativefixture.Boundary(t)}, tc, FilePair{From: src.from, To: to})
				if reject := toolrejection.AsToolReject(err); reject == nil || reject.Code != src.code {
					t.Fatalf("%s %s -> %s: err = %v, want %s", entry, src.from, to, err, src.code)
				}
				for _, dest := range []string{filepath.Join(scratchDir, "copy.txt"), filepath.Join(tmpDir, "copy.txt")} {
					if _, statErr := os.Lstat(dest); !os.IsNotExist(statErr) {
						t.Fatalf("%s %s -> %s created %s: %v", entry, src.from, to, dest, statErr)
					}
				}
			}
		}
	}
}

func TestMoveToolRenamesFile(t *testing.T) {
	tmpDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(tmpDir, "old.go"), []byte("package old"), 0o644); err != nil {
		testutil.FailErr(t, "write file", err)
	}
	tool := &MoveTool{Boundary: nativefixture.Boundary(t)}
	out, err := tool.Run(context.Background(), map[string]any{
		"moves": []any{
			map[string]any{"from": "old.go", "to": "newpkg/new.go"},
		},
	}, nativefixture.Context(tmpDir))
	testutil.FailErr(t, "move file", err)
	if !strings.Contains(out, `"moved"`) {
		t.Fatalf("out = %q", out)
	}
	if _, err := os.Stat(filepath.Join(tmpDir, "newpkg", "new.go")); err != nil {
		t.Fatal("expected new file")
	}
	if _, err := os.Stat(filepath.Join(tmpDir, "old.go")); !os.IsNotExist(err) {
		t.Fatal("old file should be gone")
	}
}

func TestMoveToolOverwritesDestination(t *testing.T) {
	tmpDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(tmpDir, "src.txt"), []byte("new"), 0o644); err != nil {
		testutil.FailErr(t, "write src", err)
	}
	if err := os.WriteFile(filepath.Join(tmpDir, "dst.txt"), []byte("old"), 0o644); err != nil {
		testutil.FailErr(t, "write dst", err)
	}
	tool := &MoveTool{Boundary: nativefixture.Boundary(t)}
	_, err := tool.Run(context.Background(), map[string]any{
		"moves": []any{
			map[string]any{"from": "src.txt", "to": "dst.txt"},
		},
	}, nativefixture.Context(tmpDir))
	testutil.FailErr(t, "move overwrite", err)
	data, err := os.ReadFile(filepath.Join(tmpDir, "dst.txt"))
	testutil.FailErr(t, "read dst", err)
	if string(data) != "new" {
		t.Fatalf("dst = %q", data)
	}
	if _, err := os.Lstat(filepath.Join(tmpDir, "src.txt")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("move left its source behind (%v)", err)
	}
}

func TestMoveToolRejectsNotFound(t *testing.T) {
	tmpDir := t.TempDir()
	tool := &MoveTool{Boundary: nativefixture.Boundary(t)}
	_, err := tool.Run(context.Background(), map[string]any{
		"moves": []any{
			map[string]any{"from": "missing.go", "to": "new.go"},
		},
	}, nativefixture.Context(tmpDir))
	var reject *toolrejection.ToolReject
	if !errors.As(err, &reject) || reject.Code != policycode.MoveNotFound {
		t.Fatalf("err = %v want MOVE_NOT_FOUND", err)
	}
}

func TestMoveToolCopiesThenRemovesAcrossRoots(t *testing.T) {
	primary := t.TempDir()
	other := t.TempDir()
	if err := os.WriteFile(filepath.Join(primary, "old.go"), []byte("package old"), 0o644); err != nil {
		testutil.FailErr(t, "write source", err)
	}
	tctx := nativefixture.Context(primary)
	tctx.Source.Roots = append(tctx.Source.Roots, projectroot.RootRef{ID: "r2", Label: "other", Path: other})
	tool := &MoveTool{Boundary: nativefixture.Boundary(t)}
	out, err := tool.Run(context.Background(), map[string]any{
		"moves": []any{map[string]any{"from": "old.go", "to": "@other/new.go"}},
	}, tctx)
	testutil.FailErr(t, "cross-root move", err)
	if !strings.Contains(out, `"moved"`) {
		t.Fatalf("out = %q", out)
	}
	if _, statErr := os.Stat(filepath.Join(primary, "old.go")); !os.IsNotExist(statErr) {
		t.Fatalf("source remains after move: %v", statErr)
	}
	data, err := os.ReadFile(filepath.Join(other, "new.go"))
	testutil.FailErr(t, "read moved destination", err)
	if string(data) != "package old" {
		t.Fatalf("destination = %q", data)
	}
}

func TestMoveAcrossRootsKeepsBothFilesWhenSourceRemovalIsDeclined(t *testing.T) {
	primary, other := t.TempDir(), t.TempDir()
	source := filepath.Join(primary, "AGENTS.md")
	destination := filepath.Join(other, "copied.txt")
	testutil.FailErr(t, "seed source", os.WriteFile(source, []byte("instructions"), 0o644))
	tctx := nativefixture.Context(primary)
	tctx.Source.Roots = append(tctx.Source.Roots, projectroot.RootRef{ID: "r2", Label: "other", Path: other})
	declined := errors.New("source removal declined")
	tctx.Files.FileChangeReview = func(_ context.Context, changes []tools.FileChange) error {
		for _, change := range changes {
			if change.Preview.Operation == "delete" && change.Path == source {
				return declined
			}
		}
		return nil
	}
	result, err := (&MoveTool{Boundary: nativefixture.Boundary(t)}).Move(t.Context(), MoveInput{
		Pairs: []FilePair{{From: "AGENTS.md", To: "@other/copied.txt"}},
	}, tctx)
	if !errors.Is(err, declined) {
		t.Fatalf("source removal = %v, want decline", err)
	}
	if len(result.Moved) != 0 || len(result.DestinationCopied) != 1 {
		t.Fatalf("partial move result = %+v", result)
	}
	for _, path := range []string{source, destination} {
		data, readErr := os.ReadFile(path)
		testutil.FailErr(t, "read retained file", readErr)
		if string(data) != "instructions" {
			t.Fatalf("%s = %q", path, data)
		}
	}
}

func TestMoveAcrossRootsKeepsCopyByteLimit(t *testing.T) {
	primary, other := t.TempDir(), t.TempDir()
	source := filepath.Join(primary, "large.bin")
	testutil.FailErr(t, "seed oversized source", os.WriteFile(source, []byte(strings.Repeat("x", int(defaultCopyMaxBytes)+1)), 0o644))
	tctx := nativefixture.Context(primary)
	tctx.Source.Roots = append(tctx.Source.Roots, projectroot.RootRef{ID: "r2", Label: "other", Path: other})
	result, err := (&MoveTool{Boundary: nativefixture.Boundary(t)}).Move(t.Context(), MoveInput{
		Pairs: []FilePair{{From: "large.bin", To: "@other/large.bin"}},
	}, tctx)
	reject := toolrejection.AsToolReject(err)
	if reject == nil || reject.Code != policycode.CopySizeExceeded || len(result.Moved)+len(result.DestinationCopied) != 0 {
		t.Fatalf("oversized move result = %+v, err = %v", result, err)
	}
	if _, err := os.Stat(source); err != nil {
		t.Fatalf("source was lost: %v", err)
	}
	if _, err := os.Stat(filepath.Join(other, "large.bin")); !os.IsNotExist(err) {
		t.Fatalf("destination crossed byte limit: %v", err)
	}
}

func TestMkdirToolCreatesPath(t *testing.T) {
	tmpDir := t.TempDir()
	tool := &MkdirTool{Boundary: nativefixture.Boundary(t)}
	out, err := tool.Run(context.Background(), map[string]any{
		"paths": []any{"internal/newpkg/sub"},
	}, nativefixture.Context(tmpDir))
	testutil.FailErr(t, "mkdir", err)
	var resp mkdirResponse
	testutil.FailErr(t, "decode mkdir", json.Unmarshal([]byte(out), &resp))
	if len(resp.Created) != 1 || resp.Created[0] != "internal/newpkg/sub" {
		t.Fatalf("resp = %+v", resp)
	}
	info, err := os.Stat(filepath.Join(tmpDir, "internal", "newpkg", "sub"))
	testutil.FailErr(t, "stat dir", err)
	if !info.IsDir() {
		t.Fatal("expected directory")
	}
}

func TestMkdirToolDefaultMode755(t *testing.T) {
	tmpDir := t.TempDir()
	tool := &MkdirTool{Boundary: nativefixture.Boundary(t)}
	_, err := tool.Run(context.Background(), map[string]any{
		"paths": []any{"bin"},
	}, nativefixture.Context(tmpDir))
	testutil.FailErr(t, "mkdir", err)
	info, err := os.Stat(filepath.Join(tmpDir, "bin"))
	testutil.FailErr(t, "stat dir", err)
	if info.Mode().Perm()&0o755 != 0o755 {
		t.Fatalf("mode = %o", info.Mode().Perm())
	}
}

func TestMkdirToolRejectsFileExists(t *testing.T) {
	tmpDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(tmpDir, "file.txt"), []byte("x"), 0o644); err != nil {
		testutil.FailErr(t, "write file", err)
	}
	tool := &MkdirTool{Boundary: nativefixture.Boundary(t)}
	_, err := tool.Run(context.Background(), map[string]any{
		"paths": []any{"file.txt"},
	}, nativefixture.Context(tmpDir))
	var reject *toolrejection.ToolReject
	if !errors.As(err, &reject) || reject.Code != policycode.MkdirFileExists {
		t.Fatalf("err = %v want MKDIR_FILE_EXISTS", err)
	}
	data, err := os.ReadFile(filepath.Join(tmpDir, "file.txt"))
	testutil.FailErr(t, "read preserved file", err)
	if string(data) != "x" {
		t.Fatalf("refused mkdir changed the file: %q", data)
	}
}

func TestMkdirToolRejects777(t *testing.T) {
	tmpDir := t.TempDir()
	tool := &MkdirTool{Boundary: nativefixture.Boundary(t)}
	_, err := tool.Run(context.Background(), map[string]any{
		"paths": []any{"bad"},
		"mode":  "777",
	}, nativefixture.Context(tmpDir))
	var reject *toolrejection.ToolReject
	if !errors.As(err, &reject) || reject.Code != policycode.MkdirModeDenied {
		t.Fatalf("err = %v want MKDIR_MODE_DENIED", err)
	}
}

func TestWriteToolCreatesMissingParentDirs(t *testing.T) {
	tmpDir := t.TempDir()
	tool := &WriteTool{Boundary: nativefixture.Boundary(t)}
	out, err := tool.Run(context.Background(), map[string]any{
		"path":    "src/newpkg/deep/nested/file.go",
		"content": "package nested\n",
	}, nativefixture.Context(tmpDir))
	testutil.FailErr(t, "write into missing directories", err)
	data, err := os.ReadFile(filepath.Join(tmpDir, "src", "newpkg", "deep", "nested", "file.go"))
	testutil.FailErr(t, "read created file", err)
	if string(data) != "package nested\n" {
		t.Fatalf("content = %q", data)
	}
	if !strings.Contains(out, "file.go") {
		t.Fatalf("out = %q", out)
	}
}

func TestMkdirToolRejectsPathEscape(t *testing.T) {
	base := t.TempDir()
	root := filepath.Join(base, "project")
	testutil.FailErr(t, "mkdir project", os.Mkdir(root, 0o755))
	tool := &MkdirTool{Boundary: nativefixture.Boundary(t)}
	_, err := tool.Run(context.Background(), map[string]any{
		"paths": []any{"../outside"},
	}, nativefixture.Context(root))
	var reject *toolrejection.ToolReject
	if !errors.As(err, &reject) || reject.Code != policycode.MkdirPathDenied {
		t.Fatalf("err = %v want MKDIR_PATH_DENIED", err)
	}
	if _, err := os.Lstat(filepath.Join(base, "outside")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("refused mkdir created a directory outside the project (%v)", err)
	}
}
