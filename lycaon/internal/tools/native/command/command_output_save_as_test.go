package command

import (
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/bgprocess"
	"github.com/lycaon/lycaon/internal/scratchexport"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
)

// One command_output occurrence reads the job once: a refused destination
// leaves the job unread, a saved read files the exact response, and a replay
// of the occurrence returns the recorded response without reading again.
func TestCommandOutputSaveAsReadsTheJobOnce(t *testing.T) {
	registry := bgprocess.NewRegistry(bgprocess.DefaultConfig(), bgprocess.Hooks{})
	t.Cleanup(func() { _ = registry.Lifecycle.Close(context.Background()) })
	handle, err := registry.StartProgram(t.Context(), bgprocess.ProgramJobSpec{
		SessionID: "sess",
		Run: func(_ context.Context, out, _ io.Writer) (bgprocess.ProgramJobResult, error) {
			_, _ = io.WriteString(out, "amber\n")
			return bgprocess.ProgramJobResult{}, nil
		},
	})
	testutil.FailErr(t, "start job", err)
	_, _, err = registry.Lifecycle.Wait(t.Context(), "sess", handle)
	testutil.FailErr(t, "wait job", err)

	scratchDir, metaDir := t.TempDir(), t.TempDir()
	toolCtx := func(invocation string) tools.ToolContext {
		return tools.ToolContext{
			Invocation: tools.Invocation{ID: invocation},
			Identity:   tools.InvocationIdentity{SessionID: "sess", MessageID: "m1", ToolCallID: invocation},
			Host: tools.InvocationHost{
				SessionScratchDir:           scratchDir,
				SessionScratchExportMetaDir: metaDir,
				ScratchExport: scratchexport.NewService(scratchexport.NewSessionQuota(1<<20), scratchexport.FileOutcomes{
					MetaRoot: func(context.Context, string) (string, error) { return metaDir, nil },
				}),
				MaxToolSpillBytes:     64 << 20,
				AuthorizeScratchWrite: func(context.Context, scratchexport.Destination) error { return nil },
			},
			Effects: tools.InvocationEffects{Out: &tools.ToolInvocationOut{}},
		}
	}
	tool := &CommandOutputTool{Registry: registry}
	args := func(dest string) map[string]any {
		return map[string]any{"handle": handle, "cursor": 0.0, "save_as": dest}
	}

	_, err = tool.Run(t.Context(), args("../escape.json"), toolCtx("refused"))
	if rej := toolrejection.AsToolReject(err); rej == nil || rej.Code != "SCRATCH_EXPORT_INVALID_DESTINATION" {
		t.Fatalf("invalid destination err = %v", err)
	}
	if known, running := registry.State("sess", handle); !known || running {
		t.Fatalf("job state changed: known=%v running=%v", known, running)
	}

	saved, err := tool.Run(t.Context(), args("out.json"), toolCtx("saved"))
	testutil.FailErr(t, "save command output", err)
	var summary struct {
		Saved struct {
			Path     string `json:"path"`
			Complete bool   `json:"complete"`
		} `json:"saved"`
	}
	testutil.FailErr(t, "decode saved summary", json.Unmarshal([]byte(saved), &summary))
	if summary.Saved.Path != "@scratch/out.json" || !summary.Saved.Complete {
		t.Fatalf("saved summary = %s", saved)
	}
	body, err := os.ReadFile(filepath.Join(scratchDir, "out.json"))
	testutil.FailErr(t, "read saved file", err)
	if !json.Valid(body) || !strings.Contains(string(body), `"text":"amber\n"`) || !strings.Contains(string(body), `"handle":"`+handle+`"`) {
		t.Fatalf("saved response = %s", body)
	}

	replayed, err := tool.Run(t.Context(), args("out.json"), toolCtx("saved"))
	testutil.FailErr(t, "replay occurrence", err)
	if replayed != saved {
		t.Fatalf("replay = %s, want %s", replayed, saved)
	}
	_, err = tool.Run(t.Context(), args("out.json"), toolCtx("collides"))
	if rej := toolrejection.AsToolReject(err); rej == nil || rej.Code != "SCRATCH_EXPORT_DESTINATION_EXISTS" {
		t.Fatalf("colliding destination err = %v", err)
	}
}
