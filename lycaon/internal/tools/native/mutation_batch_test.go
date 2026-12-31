package native

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/hostos"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	nativefixture "github.com/lycaon/lycaon/internal/tools/native/internal/testfixture"
)

func TestMutationBatchesRetainCommittedItemsOnLaterRefusal(t *testing.T) {
	cases := []struct {
		name, code string
		run        func(t *testing.T, b *sandbox.Boundary, tc tools.ToolContext) (completed int, err error)
	}{
		{"copy", "COPY_NOT_FOUND", func(t *testing.T, b *sandbox.Boundary, tc tools.ToolContext) (int, error) {
			result, err := (&CopyTool{Boundary: b}).Copy(t.Context(), CopyInput{Pairs: []FilePair{{From: "a", To: "b"}, {From: "missing", To: "c"}}}, tc)
			return len(result.Copied), err
		}},
		{"move", "MOVE_NOT_FOUND", func(t *testing.T, b *sandbox.Boundary, tc tools.ToolContext) (int, error) {
			result, err := (&MoveTool{Boundary: b}).Move(t.Context(), MoveInput{Pairs: []FilePair{{From: "a", To: "b"}, {From: "missing", To: "c"}}}, tc)
			return len(result.Moved), err
		}},
		{"delete", "DELETE_NOT_FOUND", func(t *testing.T, b *sandbox.Boundary, tc tools.ToolContext) (int, error) {
			result, err := (&DeleteTool{Boundary: b}).Delete(t.Context(), DeleteInput{Paths: []string{"a", "missing"}}, tc)
			return len(result.Deleted), err
		}},
		{"chmod", "CHMOD_NOT_FOUND", func(t *testing.T, b *sandbox.Boundary, tc tools.ToolContext) (int, error) {
			results, err := (&ChmodTool{Boundary: b}).Chmod(t.Context(), []string{"a", "missing"}, "755", tc)
			return len(results), err
		}},
		{"mkdir", "MKDIR_FILE_EXISTS", func(t *testing.T, b *sandbox.Boundary, tc tools.ToolContext) (int, error) {
			result, err := (&MkdirTool{Boundary: b}).Mkdir(t.Context(), MkdirInput{Paths: []string{"new-dir", "a"}}, tc)
			if result.Effects != 1 || len(result.Created) != 1 || result.Created[0] != "new-dir" {
				t.Fatalf("created = %+v", result)
			}
			return result.Effects, err
		}},
	}
	if (hostos.Host{}).Capabilities().NumericOwnership {
		cases = append(cases, struct {
			name, code string
			run        func(t *testing.T, b *sandbox.Boundary, tc tools.ToolContext) (completed int, err error)
		}{"chown", "CHOWN_NOT_FOUND", func(t *testing.T, b *sandbox.Boundary, tc tools.ToolContext) (int, error) {
			results, err := (&ChownTool{Boundary: b}).Chown(t.Context(), ChownInput{Paths: []string{"a", "missing"}, UID: os.Getuid(), GID: os.Getgid()}, tc)
			return len(results), err
		}})
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			testutil.FailErr(t, "seed first target", os.WriteFile(filepath.Join(root, "a"), []byte("retained"), 0o644))
			completed, err := tc.run(t, nativefixture.Boundary(t), nativefixture.Context(root))
			reject := toolrejection.AsToolReject(err)
			if reject == nil || reject.Code.String() != tc.code {
				t.Fatalf("later item refusal = %v", err)
			}
			if completed != 1 {
				t.Fatalf("completed items = %d, want the one before the refusal", completed)
			}
			switch tc.name {
			case "mkdir":
				info, statErr := os.Stat(filepath.Join(root, "new-dir"))
				testutil.FailErr(t, "stat created directory", statErr)
				if !info.IsDir() {
					t.Fatal("mkdir did not create a directory")
				}
			case "copy":
				got, readErr := os.ReadFile(filepath.Join(root, "b"))
				testutil.FailErr(t, "read committed destination", readErr)
				if string(got) != "retained" {
					t.Fatalf("destination = %q", got)
				}
				src, srcErr := os.ReadFile(filepath.Join(root, "a"))
				testutil.FailErr(t, "read copy source", srcErr)
				if string(src) != "retained" {
					t.Fatalf("copy source = %q, want retained", src)
				}
			case "move":
				got, readErr := os.ReadFile(filepath.Join(root, "b"))
				testutil.FailErr(t, "read committed destination", readErr)
				if string(got) != "retained" {
					t.Fatalf("destination = %q", got)
				}
				if _, statErr := os.Stat(filepath.Join(root, "a")); !os.IsNotExist(statErr) {
					t.Fatalf("move source still exists after committed move: %v", statErr)
				}
			case "delete":
				if _, statErr := os.Stat(filepath.Join(root, "a")); !os.IsNotExist(statErr) {
					t.Fatalf("deleted target state = %v", statErr)
				}
			case "chmod":
				info, statErr := os.Stat(filepath.Join(root, "a"))
				testutil.FailErr(t, "stat changed mode", statErr)
				if info.Mode().Perm() != 0o755 {
					t.Fatalf("mode = %o", info.Mode().Perm())
				}
			case "chown":
				uid, gid, ownerErr := fileOwnership(filepath.Join(root, "a"))
				testutil.FailErr(t, "read owner", ownerErr)
				if uid != os.Getuid() || gid != os.Getgid() {
					t.Fatalf("owner = %d:%d", uid, gid)
				}
			}
		})
	}
}

func TestCopyByteBudgetCannotOverflowToEmptySuccess(t *testing.T) {
	root := t.TempDir()
	testutil.FailErr(t, "seed source", os.WriteFile(filepath.Join(root, "a"), []byte("complete bytes"), 0o644))
	tool := &CopyTool{Boundary: nativefixture.Boundary(t)}
	output, err := tool.Copy(t.Context(), CopyInput{Pairs: []FilePair{{From: "a", To: "b"}}, MaxFileBytes: int64(1<<63 - 1)}, nativefixture.Context(root))
	testutil.FailErr(t, "copy with representable maximum", err)
	got, err := os.ReadFile(filepath.Join(root, "b"))
	testutil.FailErr(t, "read destination", err)
	if string(got) != "complete bytes" {
		t.Fatalf("copy silently truncated: %q (%+v)", got, output)
	}
}

func TestSharedTempMutationRefusalsPreserveFile(t *testing.T) {
	project, shared := t.TempDir(), t.TempDir()
	t.Setenv("TMPDIR", shared)
	path := filepath.Join(shared, "note.txt")
	testutil.FailErr(t, "seed shared file", os.WriteFile(path, []byte("original"), 0o600))
	testutil.FailErr(t, "seed source", os.WriteFile(filepath.Join(project, "source"), []byte("replacement"), 0o600))
	writeTestZip(t, filepath.Join(project, "input.zip"), map[string]string{"note.txt": "replacement"})
	b := nativefixture.Boundary(t)
	pair := []FilePair{{From: "source", To: path}}
	for name, run := range map[string]func(ctx context.Context, tc tools.ToolContext) error{
		"write": func(ctx context.Context, tc tools.ToolContext) error {
			_, err := (&WriteTool{Boundary: b}).Apply(ctx, WriteInput{Path: path, Content: "changed", Admission: WriteConversational}, tc)
			return err
		},
		"copy": func(ctx context.Context, tc tools.ToolContext) error {
			_, err := (&CopyTool{Boundary: b}).Copy(ctx, CopyInput{Pairs: pair}, tc)
			return err
		},
		"move": func(ctx context.Context, tc tools.ToolContext) error {
			_, err := (&MoveTool{Boundary: b}).Move(ctx, MoveInput{Pairs: pair}, tc)
			return err
		},
		"delete": func(ctx context.Context, tc tools.ToolContext) error {
			_, err := (&DeleteTool{Boundary: b}).Delete(ctx, DeleteInput{Paths: []string{path}}, tc)
			return err
		},
		"chmod": func(ctx context.Context, tc tools.ToolContext) error {
			_, err := (&ChmodTool{Boundary: b}).Chmod(ctx, []string{path}, "755", tc)
			return err
		},
		"mkdir": func(ctx context.Context, tc tools.ToolContext) error {
			_, err := (&MkdirTool{Boundary: b}).Mkdir(ctx, MkdirInput{Paths: []string{filepath.Join(shared, "child")}}, tc)
			return err
		},
		"restore_version": func(ctx context.Context, tc tools.ToolContext) error {
			_, err := (&RestoreVersionTool{Boundary: b}).Run(ctx, map[string]any{"path": path}, tc)
			return err
		},
		"extract_archive": func(ctx context.Context, tc tools.ToolContext) error {
			_, err := (&ExtractArchiveTool{Boundary: b}).Extract(ctx, ExtractInput{Archive: "input.zip", Dest: shared, Overwrite: true}, tc)
			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			err := run(t.Context(), nativefixture.Context(project))
			reject := toolrejection.AsToolReject(err)
			if reject == nil || reject.Code != policycode.SurveyPathEscape {
				t.Fatalf("unexpected refusal: %v", err)
			}
			data, err := os.ReadFile(path)
			testutil.FailErr(t, "read shared file", err)
			info, err := os.Stat(path)
			testutil.FailErr(t, "stat shared file", err)
			if string(data) != "original" || info.Mode().Perm() != 0600 {
				t.Fatalf("shared file = %q, mode %o", data, info.Mode().Perm())
			}
			entries, err := os.ReadDir(shared)
			testutil.FailErr(t, "inspect shared directory", err)
			if len(entries) != 1 {
				t.Fatalf("shared directory changed: %v", entries)
			}
		})
	}
}
