package promptloop

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tooloutput"
	"github.com/lycaon/lycaon/internal/toolreach"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/zstdcodec"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestTruncateToolResultForSessionClampAppendsRegisteredCode(t *testing.T) {
	results := make([]map[string]any, 0, 80)
	for i := 0; i < 80; i++ {
		results = append(results, map[string]any{
			"path": strings.Repeat("p", 96) + "/file.go",
			"type": "file",
		})
	}
	payload, err := json.Marshal(map[string]any{
		"results": results,
		"offset":  0,
		"receipt": map[string]any{"tool": "find", "paths_touched": 80, "bytes_returned": 99999, "truncated": false},
	})
	testutil.FailErr(t, "json.Marshal failed", err)
	loop := NewPromptLoopForTest(PromptLoopDeps{
		Closeout: CloseoutDeps{
			HintConfig: loadCoordinatorTestHintConfig(t),
		},
	})
	got := loop.Tools.truncateToolResultForSession(t.Context(), "find", toolResultStorageProjection{content: string(payload)}, string(payload), 8192, 0, &api.Session{ID: "s1"})
	if !strings.Contains(got.content, "Code: TOOL_SURVEY_BYTE_CLAMPED") {
		t.Fatalf("expected registered clamp banner, got %q", got.content)
	}
	if !got.facts.HasCode("TOOL_SURVEY_BYTE_CLAMPED") {
		t.Fatalf("clamp must raise its code as a fact, got %v", got.facts.Codes)
	}
	if strings.Contains(got.content, "from offset ;") {
		t.Fatalf("clamp banner must render offset vars, got %q", got.content)
	}
	if strings.Contains(got.content, "...[truncated]") {
		t.Fatalf("clamp path must preserve valid JSON without spill suffix: %q", got.content)
	}
}

func TestTruncateToolResultForSessionOverlaySpillsUnderProject(t *testing.T) {
	dataDir := t.TempDir()
	loop := NewPromptLoopForTest(PromptLoopDeps{
		Closeout: CloseoutDeps{
			HintConfig: loadCoordinatorTestHintConfig(t),
		},
		Tools: ToolsDeps{
			DataDir: dataDir,
		},
	})
	host := project.HostDataDir(dataDir, "proj-spill")
	addresses := map[string]bool{}
	for _, job := range []string{"job-1", "job-2"} {
		tail := `{"result_handle":"w-` + job + `","conflicts":[{"path":"a.go"}],"mode":"preview"}`
		payload := strings.Repeat("x", (512<<10)+len(tail)+64) + tail
		got := loop.Tools.truncateToolResultForSession(t.Context(), "preview_overlay", toolResultStorageProjection{content: payload}, payload, 4096, 0, &api.Session{
			ID:        "s1",
			ProjectID: "proj-spill",
		})
		if !strings.Contains(got.content, "Code: OVERLAY_PROMOTE_SPILL") {
			t.Fatalf("expected overlay spill banner, got tail=%q", got.content[len(got.content)-120:])
		}
		spillRel := tooloutput.ToolOutputSpillRelPath(payload)
		if addresses[spillRel] {
			t.Fatalf("duplicate transcript spill address %q", spillRel)
		}
		addresses[spillRel] = true
		if !strings.Contains(got.content, spillRel) {
			t.Fatalf("expected spill hint naming %s, got tail=%q", spillRel, got.content[len(got.content)-200:])
		}
		raw, err := os.ReadFile(filepath.Join(host, filepath.FromSlash(spillRel)))
		testutil.FailErr(t, "read spill "+job, err)
		body, err := zstdcodec.Decompress(raw)
		testutil.FailErr(t, "decompress spill "+job, err)
		if !strings.Contains(string(body), `"w-`+job+`"`) {
			t.Fatalf("spill %s holds another promotion's result", spillRel)
		}
	}
}

func TestTruncateToolResultForSessionGenericSpillsInHostData(t *testing.T) {
	dataDir := t.TempDir()
	payload := strings.Repeat("z", 4096)
	root := testutil.CheckoutRoot(t)
	loader, err := oar.NewLoader(filepath.Join(root, "schemas"))
	testutil.FailErr(t, "create loader", err)
	rules, err := loader.LoadEffectivePolicy()
	testutil.FailErr(t, "load policy", err)
	ctx := toolreach.WithRequest(t.Context(), toolreach.Offered([]string{"command"}).WithPrograms(func(string) bool { return true }))
	loop := NewPromptLoopForTest(PromptLoopDeps{
		Closeout: CloseoutDeps{
			HintConfig:    loadCoordinatorTestHintConfig(t),
			HintNextSteps: tools.HintNextStepsResolver(rules),
		},
		Tools: ToolsDeps{
			DataDir: dataDir,
		},
	})
	got := loop.Tools.truncateToolResultForSession(ctx, "read", toolResultStorageProjection{content: payload}, payload, 512, 0, &api.Session{
		ID:        "s1",
		ProjectID: "proj-spill",
	})
	if !strings.Contains(got.content, "Code: TOOL_OUTPUT_TRUNCATED") {
		t.Fatalf("expected truncation banner, got tail=%q", got.content[max(0, len(got.content)-200):])
	}
	// Spill hints expose only host-data-relative paths.
	if !strings.Contains(got.content, tooloutput.ToolOutputSpillDir+"/") || !strings.Contains(got.content, "sed -n") {
		t.Fatalf("expected spill read hint, got tail=%q", got.content[max(0, len(got.content)-200):])
	}
	if strings.Contains(got.content, ".config/paintedwolf") {
		t.Fatalf("banner must advertise only a relative spill path, got %q", got.content)
	}
	if strings.Contains(got.content, dataDir) || strings.Contains(got.content, "projects/proj-spill") {
		t.Fatalf("banner must advertise relative wire path only, got %q", got.content)
	}
	host := project.HostDataDir(dataDir, "proj-spill")
	matches, _ := filepath.Glob(filepath.Join(host, filepath.FromSlash(tooloutput.ToolOutputSpillDir), "*.txt"))
	if len(matches) != 1 {
		t.Fatalf("expected exactly one spill file, found %d", len(matches))
	}
	raw, err := os.ReadFile(matches[0])
	if err != nil {
		t.Fatalf("read spill file: %v", err)
	}
	// Spill bodies are stored zstd-compressed on disk (blobstore.Store).
	data, err := zstdcodec.Decompress(raw)
	if err != nil || string(data) != payload {
		t.Fatalf("spill file must hold full bytes: err=%v len=%d want %d", err, len(data), len(payload))
	}
}

func TestSpillRecoveryUsesRetainedByteBudget(t *testing.T) {
	for _, path := range []string{"", "tool-output/retained.txt"} {
		for _, size := range []int{1, 8 << 20, (8 << 20) + 1} {
			vars := spillHintVars(tooloutput.WireSpillOutcome{SpillPath: path, SpillBytes: size, OriginalBytes: size + 100})
			cap, ok := vars["max_file_bytes"].(int)
			if !ok || cap <= 0 {
				t.Fatalf("missing read input budget: %#v", vars)
			}
			if vars["spill_readable"] != (path != "" && size <= cap) {
				t.Fatalf("unreadable spill advertised: %#v", vars)
			}
			if vars["spill_bytes"] != size || vars["original_bytes"] != size+100 {
				t.Fatal("retained and original sizes conflated")
			}
		}
	}
}

func TestFitTruncatedToolOutputWithBannerTinyLimitsPreserveIndicator(t *testing.T) {
	preview := strings.Repeat("狼", 200)
	const code = "TOOL_OUTPUT_TRUNCATED"
	const hint = "Full output spilled to tool-output/abc.txt; read with sed -n 1,50p."

	for _, tc := range []struct {
		name     string
		maxBytes int
		wantSub  string
	}{
		{"full_banner_plus_body", 512, "Code: TOOL_OUTPUT_TRUNCATED"},
		{"compact_with_code", 40, "[truncated] Code: TOOL_OUTPUT_TRUNCATED"},
		{"code_only_tight", 28, "Code: TOOL_OUTPUT_TRUNCATED"},
		{"marker_only_very_tiny", 16, "[truncated]"},
		{"sub_marker_tiny", 5, "[trun"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := fitTruncatedToolOutputWithBanner(preview, code, hint, tc.maxBytes)
			if len(got) > tc.maxBytes {
				t.Fatalf("len=%d exceeds maxBytes=%d: %q", len(got), tc.maxBytes, got)
			}
			if !strings.Contains(got, tc.wantSub) {
				t.Fatalf("expected %q in %q", tc.wantSub, got)
			}
		})
	}
}
