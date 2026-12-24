package promptloop

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/outputviews"
	"github.com/lycaon/lycaon/internal/session/store/storetest"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

type keptHarness struct {
	loop      *PromptLoop
	sess      *api.Session
	outputDir string
	origins   map[string][]string
	originErr error
	blocked   string
}

func newKeptHarness(t *testing.T) *keptHarness {
	t.Helper()
	store := storetest.New(t, testdbseed.DefaultProjectID)
	sess, err := store.Sessions.Create(t.Context(), api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)
	dataDir := t.TempDir()
	h := &keptHarness{sess: sess, outputDir: t.TempDir(), origins: map[string][]string{}}
	h.loop = NewPromptLoopForTest(PromptLoopDeps{
		Closeout: CloseoutDeps{
			HintConfig: loadCoordinatorTestHintConfig(t),
			EvaluateContentAnchor: func(_ context.Context, _ *api.Session, _ string, observed oar.ContentObservation, _ string, _ map[string]any) (*guidance.Refusal, bool) {
				for _, segment := range observed.Segments {
					if h.blocked != "" && strings.Contains(segment.Content, h.blocked) {
						return &guidance.Refusal{}, true
					}
				}
				return nil, false
			},
		},
		Tools: ToolsDeps{
			PolicyCode:  stockPolicyCode,
			DataDir:     dataDir,
			OutputViews: outputviews.New(store.DB(), dataDir, 0),
			RecordResultOrigin: func(_ context.Context, _ *api.Session, _, path string, sources []string) error {
				if _, err := os.Stat(h.file(path)); err == nil && h.origins[path] == nil {
					return fmt.Errorf("%s existed before its origin was recorded", path)
				}
				h.origins[path] = slices.Clone(sources)
				return h.originErr
			},
		},
	})
	return h
}

func (h *keptHarness) file(outputPath string) string {
	return filepath.Join(h.outputDir, filepath.FromSlash(strings.TrimPrefix(outputPath, "@output/")))
}

// deliver runs the step between a tool's return and the reply.
func (h *keptHarness) deliver(t *testing.T, callID, reply string, kept *tools.KeptResult) toolInvocation {
	t.Helper()
	run := toolInvocation{content: reply, facts: guidance.ToolResultFacts{}, captures: toolCaptures{keptResult: kept}}
	h.loop.Batch.keepResult(t.Context(), h.sess, api.ToolCall{ID: callID, Name: "fetch_url"}, tools.ToolContext{Host: tools.InvocationHost{SessionOutputDir: h.outputDir}}, &run)
	return run
}

// namedOutput is the path in the last line of a reply.
func namedOutput(t *testing.T, reply string) string {
	t.Helper()
	line := reply[strings.LastIndex(strings.TrimSuffix(reply, "\n"), "\n")+1:]
	path, named := strings.CutPrefix(strings.TrimSpace(line), "output_path: ")
	if !named {
		return ""
	}
	return path
}

func TestAToolsWholeResultIsKeptAndNamed(t *testing.T) {
	h := newKeptHarness(t)
	whole := strings.Repeat("one line of the page\n", 2000)
	for _, reply := range []string{"the first lines\n", `{"id":"page"}`} {
		path := namedOutput(t, h.deliver(t, "call-1", reply, &tools.KeptResult{Text: whole, Sources: []string{"https://a.example.test/"}}).content)
		got, err := os.ReadFile(h.file(path))
		testutil.FailErr(t, "read the named file", err)
		if string(got) != whole {
			t.Fatalf("kept %d bytes, want the whole result of %d", len(got), len(whole))
		}
		if !slices.Equal(h.origins[path], []string{"https://a.example.test/"}) {
			t.Fatalf("origin of %s = %v", path, h.origins[path])
		}
	}
}

func TestTheSameTextFromTheSameSourceIsOneFile(t *testing.T) {
	h := newKeptHarness(t)
	keep := func(call, text, source string) string {
		return namedOutput(t, h.deliver(t, call, "reply", &tools.KeptResult{Text: text, Sources: []string{source}}).content)
	}
	first := keep("call-1", "text", "https://a.example.test/")
	if first == "" || keep("call-2", "text", "https://a.example.test/") != first {
		t.Fatal("the same page read again is not the same file")
	}
	if keep("call-3", "text", "https://b.example.test/") == first {
		t.Fatal("two sources share one file")
	}
	if keep("call-4", "other text", "https://a.example.test/") == first {
		t.Fatal("two texts share one file")
	}
}

func TestNothingIsNamedThatIsNotKept(t *testing.T) {
	kept := &tools.KeptResult{Text: "visible text, withheld text", Sources: []string{"https://a.example.test/"}}
	for name, prepare := range map[string]func(*keptHarness){
		"withheld by policy": func(h *keptHarness) { h.blocked = "withheld text" },
		"origin not recorded": func(h *keptHarness) {
			h.originErr = errors.New("store unavailable")
		},
	} {
		t.Run(name, func(t *testing.T) {
			h := newKeptHarness(t)
			prepare(h)
			reply := `{"text":"` + strings.Repeat("words ", 3000) + `"}`
			if got := h.deliver(t, "call-1", reply, kept).content; got != reply {
				t.Errorf("reply changed to %s", got)
			}
			files, err := filepath.Glob(filepath.Join(h.outputDir, "results", "*"))
			testutil.FailErr(t, "list results", err)
			if len(files) != 0 {
				t.Errorf("files left behind: %v", files)
			}
		})
	}
}

func TestAShortenedReplyLeavesTheRestInItsFile(t *testing.T) {
	h := newKeptHarness(t)
	results := make([]map[string]string, 30)
	for i := range results {
		results[i] = map[string]string{"url": fmt.Sprintf("https://a.example.test/%d", i), "content": strings.Repeat("words ", 300)}
	}
	raw, err := json.Marshal(map[string]any{"results": results})
	testutil.FailErr(t, "encode results", err)
	got := h.deliver(t, "call-1", string(raw), &tools.KeptResult{Text: string(raw), Sources: []string{"web_search"}}).content
	var reply struct {
		Results []any `json:"results"`
		Total   int   `json:"results_total"`
	}
	testutil.FailErr(t, "decode reply", json.NewDecoder(strings.NewReader(got)).Decode(&reply))
	if len(got) > tools.KeptReplyBytes+200 || len(reply.Results) == 0 || reply.Total != len(results) {
		t.Errorf("reply of %d bytes shows %d of %d results", len(got), len(reply.Results), reply.Total)
	}
	file, err := os.ReadFile(h.file(namedOutput(t, got)))
	testutil.FailErr(t, "read the whole result", err)
	if string(file) != string(raw) {
		t.Error("the file is not the whole result")
	}
}

// Where a long text is cut depends on the room alone, so the reply shows the
// beginning and the end of what the file holds.
func TestAShortViewUsesItsRoomForTheText(t *testing.T) {
	h := newKeptHarness(t)
	text := "the beginning " + strings.Repeat("words ", 10_000) + "the end"
	raw, err := json.Marshal(map[string]any{"id": "terminal", "text": text, "next_cursor": 60_021})
	testutil.FailErr(t, "encode read", err)
	got := h.deliver(t, "call-1", string(raw), &tools.KeptResult{Text: string(raw), Sources: []string{"terminal:1"}}).content
	var reply struct {
		Text   string `json:"text"`
		Cursor int    `json:"next_cursor"`
	}
	testutil.FailErr(t, "decode reply", json.NewDecoder(strings.NewReader(got)).Decode(&reply))
	if len(got) > tools.KeptReplyBytes+200 || len(reply.Text) < tools.KeptReplyBytes/2 || reply.Cursor != 60_021 ||
		!strings.HasPrefix(reply.Text, "the beginning") || !strings.HasSuffix(reply.Text, "the end") {
		t.Fatalf("reply of %d bytes: %s", len(got), got)
	}
}
