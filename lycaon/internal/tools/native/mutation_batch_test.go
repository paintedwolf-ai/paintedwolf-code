package native

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	nativefixture "github.com/lycaon/lycaon/internal/tools/native/internal/testfixture"
)

type batchMutationTool interface {
	Run(context.Context, map[string]any, tools.ToolContext) (string, error)
}

func TestMutationBatchesRetainCommittedItemsOnLaterRefusal(t *testing.T) {
	cases := []struct {
		name, field, code string
		tool              func(*sandbox.Boundary) batchMutationTool
		args              map[string]any
	}{
		{"copy", "copied", "COPY_NOT_FOUND", func(b *sandbox.Boundary) batchMutationTool { return &CopyTool{Boundary: b} }, map[string]any{"copies": []any{map[string]any{"from": "a", "to": "b"}, map[string]any{"from": "missing", "to": "c"}}}},
		{"move", "moved", "MOVE_NOT_FOUND", func(b *sandbox.Boundary) batchMutationTool { return &MoveTool{Boundary: b} }, map[string]any{"moves": []any{map[string]any{"from": "a", "to": "b"}, map[string]any{"from": "missing", "to": "c"}}}},
		{"delete", "deleted", "DELETE_NOT_FOUND", func(b *sandbox.Boundary) batchMutationTool { return &DeleteTool{Boundary: b} }, map[string]any{"paths": []any{"a", "missing"}}},
		{"chmod", "results", "CHMOD_NOT_FOUND", func(b *sandbox.Boundary) batchMutationTool { return &ChmodTool{Boundary: b} }, map[string]any{"paths": []any{"a", "missing"}, "mode": "755"}},
	}
	if chownSupported() {
		cases = append(cases, struct {
			name, field, code string
			tool              func(*sandbox.Boundary) batchMutationTool
			args              map[string]any
		}{"chown", "results", "CHOWN_NOT_FOUND", func(b *sandbox.Boundary) batchMutationTool { return &ChownTool{Boundary: b} }, map[string]any{"paths": []any{"a", "missing"}, "owner": "current"}})
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			testutil.FailErr(t, "seed first target", os.WriteFile(filepath.Join(root, "a"), []byte("retained"), 0o644))
			output, err := tc.tool(nativefixture.Boundary(t)).Run(t.Context(), tc.args, nativefixture.Context(root))
			reject := toolrejection.AsToolReject(err)
			if reject == nil || reject.Code.String() != tc.code {
				t.Fatalf("later item refusal = %v", err)
			}
			var receipt struct {
				BatchComplete bool                       `json:"batch_complete"`
				Completed     map[string]json.RawMessage `json:"completed"`
			}
			testutil.FailErr(t, "decode partial receipt", json.Unmarshal([]byte(output), &receipt))
			var items []json.RawMessage
			testutil.FailErr(t, "decode committed items", json.Unmarshal(receipt.Completed[tc.field], &items))
			if receipt.BatchComplete || len(items) != 1 {
				t.Fatalf("partial receipt = %s", output)
			}
			switch tc.name {
			case "copy", "move":
				got, readErr := os.ReadFile(filepath.Join(root, "b"))
				testutil.FailErr(t, "read committed destination", readErr)
				if string(got) != "retained" {
					t.Fatalf("destination = %q", got)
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

func TestMkdirReportsDirectoriesCreatedBeforeARefusal(t *testing.T) {
	root := t.TempDir()
	testutil.FailErr(t, "seed file", os.WriteFile(filepath.Join(root, "a"), []byte("retained"), 0o644))
	result, err := (&MkdirTool{Boundary: nativefixture.Boundary(t)}).Mkdir(t.Context(), MkdirInput{Paths: []string{"new-dir", "a"}}, nativefixture.Context(root))
	if reject := toolrejection.AsToolReject(err); reject == nil || reject.Code != policycode.MkdirFileExists {
		t.Fatalf("mkdir over a file = %v", err)
	}
	info, statErr := os.Stat(filepath.Join(root, "new-dir"))
	testutil.FailErr(t, "stat created directory", statErr)
	if !info.IsDir() || result.Effects != 1 || len(result.Created) != 1 || result.Created[0] != "new-dir" {
		t.Fatalf("created = %+v", result)
	}
}

func TestMkdirRefusesTheSharedTemporaryDirectory(t *testing.T) {
	project, shared := t.TempDir(), t.TempDir()
	t.Setenv("TMPDIR", shared)
	child := filepath.Join(shared, "child")
	_, err := (&MkdirTool{Boundary: nativefixture.Boundary(t)}).Mkdir(t.Context(), MkdirInput{Paths: []string{child}}, nativefixture.Context(project))
	if reject := toolrejection.AsToolReject(err); reject == nil || reject.Code != policycode.SurveyPathEscape {
		t.Fatalf("unexpected refusal: %v", err)
	}
	if _, err := os.Lstat(child); !os.IsNotExist(err) {
		t.Fatalf("refused mkdir changed the shared directory: %v", err)
	}
}

func TestInterruptedMutationReceiptRetainsCancellation(t *testing.T) {
	output, err := interruptedMutationBatch(deleteResponse{Deleted: []string{"done"}}, context.Canceled)
	if !errors.Is(err, context.Canceled) || output == "" {
		t.Fatalf("interruption lost receipt or identity: %q %v", output, err)
	}
}

func TestCopyByteBudgetCannotOverflowToEmptySuccess(t *testing.T) {
	root := t.TempDir()
	testutil.FailErr(t, "seed source", os.WriteFile(filepath.Join(root, "a"), []byte("complete bytes"), 0o644))
	tool := &CopyTool{Boundary: nativefixture.Boundary(t)}
	output, err := tool.Run(t.Context(), map[string]any{
		"copies": []any{map[string]any{"from": "a", "to": "b"}}, "max_file_bytes": int64(1<<63 - 1),
	}, nativefixture.Context(root))
	testutil.FailErr(t, "copy with representable maximum", err)
	got, err := os.ReadFile(filepath.Join(root, "b"))
	testutil.FailErr(t, "read destination", err)
	if string(got) != "complete bytes" {
		t.Fatalf("copy silently truncated: %q (%s)", got, output)
	}
	for _, invalid := range []any{0, -1, 0.5, float64(1 << 63), "100"} {
		_, _, err := parseCopyPairs(map[string]any{"max_file_bytes": invalid})
		if reject := toolrejection.AsToolReject(err); reject == nil || reject.Code != policycode.ToolArgsInvalid {
			t.Fatalf("budget %v accepted or misclassified: %v", invalid, err)
		}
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
	for _, tc := range []struct {
		name string
		tool batchMutationTool
		args map[string]any
	}{
		{"write", &WriteTool{Boundary: b}, map[string]any{"path": path, "content": "changed"}},
		{"copy", &CopyTool{Boundary: b}, map[string]any{"copies": []any{map[string]any{"from": "source", "to": path}}}},
		{"move", &MoveTool{Boundary: b}, map[string]any{"moves": []any{map[string]any{"from": "source", "to": path}}}},
		{"delete", &DeleteTool{Boundary: b}, map[string]any{"paths": []any{path}}},
		{"chmod", &ChmodTool{Boundary: b}, map[string]any{"paths": []any{path}, "mode": "755"}},
		{"restore_version", &RestoreVersionTool{Boundary: b}, map[string]any{"path": path}},
		{"extract_archive", &ExtractArchiveTool{Boundary: b}, map[string]any{"path": "input.zip", "dest": shared}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := tc.tool.Run(t.Context(), tc.args, nativefixture.Context(project))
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
