package trainingcapture

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

func configure(t *testing.T, root string) {
	t.Helper()
	t.Setenv("PW_TRAINING_CAPTURE_DIR", root)
	t.Setenv("PW_TRAINING_EPOCH", "fixture")
	t.Setenv("PW_TRAINING_STUDENTS", `[{"provider":"student","model":"student-e4b"}]`)
}

func TestCollectionRequiresExplicitConfiguration(t *testing.T) {
	for _, tc := range []struct {
		name  string
		unset func(t *testing.T)
	}{
		{name: "missing students", unset: func(t *testing.T) { t.Setenv("PW_TRAINING_STUDENTS", "") }},
		{name: "missing epoch", unset: func(t *testing.T) { t.Setenv("PW_TRAINING_EPOCH", "") }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			configure(t, root)
			tc.unset(t)
			ctx, capture := Begin(context.Background(), "s", "m", "o")
			req := Prepare(ctx, modelcall.CompletionRequest{}, Policy{})
			if capture != nil || req.ControlCapture != nil {
				t.Fatalf("disabled collection (%s) must not collect", tc.name)
			}
			Observe(ctx, nil, false, "", "")
			Settled(ctx, "", api.Message{})
			TurnCommitted(ctx, "s", "m")
			ObserveUtility(ctx, "compaction", nil)
			if err := capture.Finish(); err != nil {
				testutil.FailErr(t, "disabled capture", err)
			}
			entries, err := os.ReadDir(root)
			testutil.FailErr(t, "read capture root", err)
			if len(entries) != 0 {
				t.Fatalf("disabled collection wrote %d entries to %s", len(entries), root)
			}
		})
	}
}

// fixturePolicy flags messages carrying "MANAGED-SECRET" and renders the
// screened request as the student provider would, tagging it so a test can
// tell the training input from the teacher dispatch.
func fixturePolicy(renderErr error) Policy {
	return Policy{
		StorageChanges: func(msg api.Message) bool { return strings.Contains(msg.Content, "MANAGED-SECRET") },
		Render: func(_ context.Context, provider, model string, req modelcall.CompletionRequest) (string, []byte, error) {
			if renderErr != nil {
				return "", nil, renderErr
			}
			body, err := json.Marshal(map[string]any{"rendered_for": provider + "/" + model, "messages": len(req.Messages)})
			return "ollama", body, err
		},
		Surface: func(_ context.Context, offered []string) (PromptSurface, error) {
			surface := PromptSurface{Units: []RenderedUnit{}, TurnLoadReceiptID: 7}
			for _, name := range offered {
				surface.Tools = append(surface.Tools, OfferedTool{Tool: name, Source: "standing"})
			}
			return surface, nil
		},
	}
}

type admission struct {
	name, want    string
	messages      []api.Message
	retry, failed bool
	settle        bool
	raw, settled  []api.ToolCall
	content       string
	policy        *Policy
	noSource      bool
}

func readCapture(t *testing.T, tc admission) Record {
	t.Helper()
	root := t.TempDir()
	configure(t, root)
	ctx, capture := Begin(context.Background(), "session", "message", "output")
	policy := fixturePolicy(nil)
	if tc.policy != nil {
		policy = *tc.policy
	}
	messages := tc.messages
	if messages == nil {
		messages = []api.Message{{Role: api.MessageRoleUser, Content: "hello"}}
	}
	req := Prepare(ctx, modelcall.CompletionRequest{Messages: messages, Debug: modelcall.RequestDebug{CallID: "call"}}, policy)
	dispatch := func() {
		if tc.noSource {
			req.ControlCapture.Record([]byte(`{"teacher":true}`))
			return
		}
		req.ControlCapture.RecordDispatch(req, []byte(`{"teacher":true}`))
	}
	dispatch()
	if tc.retry {
		dispatch()
	}
	Observe(ctx, &modelcall.Completion{Content: "answer", ToolCalls: tc.raw}, tc.failed, "fireworks-deepseek", "deepseek-v4p1-flash")
	content := tc.content
	if content == "" {
		content = "answer"
	}
	if tc.settle {
		Settled(ctx, "output", api.Message{Content: content, ToolCalls: tc.settled})
	}
	if err := capture.Finish(); err != nil {
		testutil.FailErr(t, "finish", err)
	}
	files, err := filepath.Glob(filepath.Join(root, "*.json"))
	if err != nil {
		testutil.FailErr(t, "list", err)
	}
	if len(files) != 1 {
		t.Fatalf("files = %v", files)
	}
	info, err := os.Stat(files[0])
	if err != nil {
		testutil.FailErr(t, "stat", err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatal("capture is not private")
	}
	data, err := os.ReadFile(files[0])
	if err != nil {
		testutil.FailErr(t, "read", err)
	}
	var got Record
	testutil.FailErr(t, "decode", json.Unmarshal(data, &got))
	if got.Reason != tc.want {
		t.Fatalf("reason = %q, want %q", got.Reason, tc.want)
	}
	if tc.want != "" && (len(got.Request) != 0 || len(got.StudentRequest) != 0 || len(got.Response) != 0) {
		t.Fatal("excluded payload persisted")
	}
	if tc.want == "" {
		if string(got.Request) != `{"teacher":true}` || len(got.Response) == 0 {
			t.Fatal("lost the exact teacher dispatch or the target")
		}
		if !strings.Contains(string(got.StudentRequest), `"rendered_for":"student/student-e4b"`) || got.StudentKind != "ollama" {
			t.Fatalf("student request = %s (%s)", got.StudentRequest, got.StudentKind)
		}
	}
	if got.Provider != "fireworks-deepseek" || got.Model != "deepseek-v4p1-flash" {
		t.Fatalf("dispatch identity = %q/%q", got.Provider, got.Model)
	}
	return got
}

func TestTrainingCaptureAdmission(t *testing.T) {
	missing := Policy{StorageChanges: fixturePolicy(nil).StorageChanges}
	unservable := fixturePolicy(errors.New("prompt exceeds the student's window"))
	unsurfaced := fixturePolicy(nil)
	unsurfaced.Surface = func(context.Context, []string) (PromptSurface, error) {
		return PromptSurface{}, errors.New("ledger closed")
	}
	for _, tc := range []admission{
		{name: "exact", settle: true},
		{name: "retry", retry: true, settle: true, want: "ambiguous_dispatch"},
		{name: "unsettled", want: "unsettled_output"},
		{name: "failed_stays_failed", failed: true, settle: true, want: "provider_failed"},
		{name: "content_changed", settle: true, content: "changed", want: "host_modified_response"},
		{name: "durable_policy", settle: true, want: "transcript_policy_changes_request",
			messages: []api.Message{{Role: api.MessageRoleUser, Content: "hi"}, {Role: api.MessageRoleTool, Content: "MANAGED-SECRET value"}}},
		{name: "student_cannot_be_served", settle: true, policy: &unservable, want: "student_cannot_be_served"},
		{name: "no_renderer", settle: true, policy: &missing, want: "collection_policy_unavailable"},
		{name: "surface_unavailable", settle: true, policy: &unsurfaced, want: "prompt_surface_unavailable"},
		{name: "adapter_recorded_no_source", settle: true, noSource: true, want: "dispatch_source_unrecorded"},
	} {
		t.Run(tc.name, func(t *testing.T) { readCapture(t, tc) })
	}
}

func TestPolicyFindingNamesTheMessage(t *testing.T) {
	got := readCapture(t, admission{settle: true, want: "transcript_policy_changes_request",
		messages: []api.Message{{Role: api.MessageRoleUser, Content: "hi"}, {Role: api.MessageRoleTool, Content: "MANAGED-SECRET"}}})
	if got.PolicyLocation != "messages[1]" {
		t.Fatalf("location = %q", got.PolicyLocation)
	}
}

func TestHostNormalizationBecomesTheTarget(t *testing.T) {
	read := api.ToolCall{ID: "provider-1", Name: "read", Args: map[string]any{"path": "a.go"}}
	settled := api.ToolCall{ID: "host-1", Name: "read", Args: map[string]any{"path": "a.go"}, DisplayTitle: "a.go"}
	got := readCapture(t, admission{settle: true, raw: []api.ToolCall{read, read}, settled: []api.ToolCall{settled}})
	if !slices.Equal(got.Normalized, []string{"dropped_calls", "call_ids"}) || len(got.ModifiedFields) != 0 {
		t.Fatalf("normalized = %v, modified = %v", got.Normalized, got.ModifiedFields)
	}
	var target response
	testutil.FailErr(t, "decode target", json.Unmarshal(got.Response, &target))
	if len(target.Calls) != 1 || target.Calls[0].ID != "host-1" {
		t.Fatalf("target calls = %+v, want the settled call the receipt names", target.Calls)
	}
}

func TestChangedArgumentsExcludeTheTurn(t *testing.T) {
	raw := api.ToolCall{ID: "c", Name: "read", Args: map[string]any{"path": "a.go"}}
	changed := api.ToolCall{ID: "c", Name: "read", Args: map[string]any{"path": "b.go"}}
	got := readCapture(t, admission{settle: true, raw: []api.ToolCall{raw}, settled: []api.ToolCall{changed}, want: "host_modified_response"})
	if !slices.Equal(got.ModifiedFields, []string{"tool_calls"}) {
		t.Fatalf("modified = %v", got.ModifiedFields)
	}
}

func TestInPlaceArgumentMutationAfterObserveExcludesTheTurn(t *testing.T) {
	root := t.TempDir()
	configure(t, root)
	ctx, capture := Begin(context.Background(), "session", "message", "output")
	req := Prepare(ctx, modelcall.CompletionRequest{
		Messages: []api.Message{{Role: api.MessageRoleUser, Content: "hello"}},
		Debug:    modelcall.RequestDebug{CallID: "call"},
	}, fixturePolicy(nil))
	req.ControlCapture.RecordDispatch(req, []byte(`{"teacher":true}`))
	sharedArgs := map[string]any{"path": "a.go"}
	call := api.ToolCall{ID: "c", Name: "read", Args: sharedArgs}
	Observe(ctx, &modelcall.Completion{Content: "answer", ToolCalls: []api.ToolCall{call}}, false, "teacher", "teacher-model")
	sharedArgs["path"] = "b.go"
	Settled(ctx, "output", api.Message{Content: "answer", ToolCalls: []api.ToolCall{call}})
	testutil.FailErr(t, "finish", capture.Finish())
	files, err := filepath.Glob(filepath.Join(root, "*.json"))
	testutil.FailErr(t, "list", err)
	if len(files) != 1 {
		t.Fatalf("files = %v", files)
	}
	data, err := os.ReadFile(files[0])
	testutil.FailErr(t, "read", err)
	var got Record
	testutil.FailErr(t, "decode", json.Unmarshal(data, &got))
	if got.Reason != "host_modified_response" || !slices.Equal(got.ModifiedFields, []string{"tool_calls"}) {
		t.Fatalf("reason = %q modified = %v, want host_modified_response [tool_calls]", got.Reason, got.ModifiedFields)
	}
}

func TestMissingCallsExclusionRules(t *testing.T) {
	readA := api.ToolCall{ID: "c1", Name: "read", Args: map[string]any{"path": "a.go"}}
	readB := api.ToolCall{ID: "c2", Name: "read", Args: map[string]any{"path": "b.go"}}
	empty := api.ToolCall{ID: "c3", Name: "read"}

	for _, tc := range []struct {
		name           string
		raw, settled   []api.ToolCall
		wantReason     string
		wantNormalized []string
		wantModified   []string
	}{
		{
			name:         "dropped trailing call with args",
			raw:          []api.ToolCall{readA, readB},
			settled:      []api.ToolCall{readA},
			wantReason:   "host_modified_response",
			wantModified: []string{"tool_calls"},
		},
		{
			name:         "dropped leading call with args",
			raw:          []api.ToolCall{readA, readB},
			settled:      []api.ToolCall{readB},
			wantReason:   "host_modified_response",
			wantModified: []string{"tool_calls"},
		},
		{
			name:         "dropped all duplicates",
			raw:          []api.ToolCall{readA, readA},
			settled:      nil,
			wantReason:   "host_modified_response",
			wantModified: []string{"tool_calls"},
		},
		{
			name:           "dropped argumentless sibling allowed",
			raw:            []api.ToolCall{readA, empty},
			settled:        []api.ToolCall{readA},
			wantNormalized: []string{"dropped_calls"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := readCapture(t, admission{
				settle:  true,
				raw:     tc.raw,
				settled: tc.settled,
				want:    tc.wantReason,
			})
			if !slices.Equal(got.Normalized, tc.wantNormalized) {
				t.Fatalf("normalized = %v, want %v", got.Normalized, tc.wantNormalized)
			}
			if !slices.Equal(got.ModifiedFields, tc.wantModified) {
				t.Fatalf("modified = %v, want %v", got.ModifiedFields, tc.wantModified)
			}
		})
	}
}

func TestTurnCommittedWritesAHostFact(t *testing.T) {
	root := t.TempDir()
	configure(t, root)
	TurnCommitted(context.Background(), "session", "message")
	files, err := filepath.Glob(filepath.Join(root, "*.json"))
	testutil.FailErr(t, "list", err)
	if len(files) != 1 {
		t.Fatalf("files = %v", files)
	}
	data, err := os.ReadFile(files[0])
	testutil.FailErr(t, "read", err)
	var fact Fact
	testutil.FailErr(t, "decode", json.Unmarshal(data, &fact))
	if fact.Schema != "pw-training-fact/1" || fact.Kind != "turn_committed" || fact.SessionID != "session" || fact.MessageID != "message" || fact.DecidedAt == "" {
		t.Fatalf("fact = %+v", fact)
	}
}

func TestSharedTurnRendersEachStudentAndExcludesReasoning(t *testing.T) {
	root := t.TempDir()
	configure(t, root)
	t.Setenv("PW_TRAINING_STUDENTS", `[{"provider":"student","model":"e4b"},{"provider":"student","model":"12b"}]`)
	ctx, capture := Begin(t.Context(), "session", "message", "output")
	req := Prepare(ctx, modelcall.CompletionRequest{Messages: []api.Message{{Role: api.MessageRoleUser, Content: "inspect"}}, Debug: modelcall.RequestDebug{CallID: "shared"}}, fixturePolicy(nil))
	req.ControlCapture.RecordDispatch(req, []byte(`{"teacher":true}`))
	Observe(ctx, &modelcall.Completion{Content: "answer", Reasoning: "private reasoning"}, false, "teacher", "model")
	Settled(ctx, "output", api.Message{Content: "answer"})
	if err := capture.Finish(); err != nil {
		testutil.FailErr(t, "capture.Finish failed", err)
	}
	paths, err := filepath.Glob(filepath.Join(root, "*.json"))
	if err != nil || len(paths) != 2 {
		t.Fatalf("captures = %v, error = %v", paths, err)
	}
	students := map[string]bool{}
	for _, path := range paths {
		body, err := os.ReadFile(path)
		testutil.FailErr(t, "read file", err)
		var record Record
		if err := json.Unmarshal(body, &record); err != nil {
			testutil.FailErr(t, "unmarshal JSON document", err)
		}
		if record.Reason != "" || record.CallID != "shared" || strings.Contains(string(body), "private reasoning") {
			t.Fatalf("unexpected capture: %s", body)
		}
		if !strings.Contains(string(record.StudentRequest), "student/"+record.StudentModel) {
			t.Fatalf("wrong student request: %s", record.StudentRequest)
		}
		students[record.StudentModel] = true
	}
	if !students["e4b"] || !students["12b"] {
		t.Fatalf("students = %v", students)
	}
}

func TestInvalidStudentSetDisablesCapture(t *testing.T) {
	configure(t, t.TempDir())
	for _, value := range []string{`null`, `[]`, `{}`, `[{"provider":"student"}]`, `[{"provider":"p","model":"m"},{"provider":"p","model":"m"}]`} {
		t.Setenv("PW_TRAINING_STUDENTS", value)
		if _, capture := Begin(t.Context(), "s", "m", "o"); capture != nil {
			t.Fatalf("accepted invalid student set %s", value)
		}
	}
}

func TestTheCaptureRecordsTheSurfaceOfTheOfferedTools(t *testing.T) {
	root := t.TempDir()
	configure(t, root)
	ctx, capture := Begin(context.Background(), "session", "message", "output")
	req := Prepare(ctx, modelcall.CompletionRequest{Messages: []api.Message{{Role: api.MessageRoleUser, Content: "hi"}},
		Tools: []tools.ToolMeta{{Name: "read"}, {Name: "command"}}}, fixturePolicy(nil))
	req.ControlCapture.RecordDispatch(req, []byte(`{"teacher":true}`))
	Observe(ctx, &modelcall.Completion{Content: "answer"}, false, "teacher", "teacher-model")
	Settled(ctx, "output", api.Message{Content: "answer"})
	testutil.FailErr(t, "finish", capture.Finish())
	files, err := filepath.Glob(filepath.Join(root, "*.json"))
	testutil.FailErr(t, "list", err)
	raw, err := os.ReadFile(files[0])
	testutil.FailErr(t, "read", err)
	var got Record
	testutil.FailErr(t, "decode", json.Unmarshal(raw, &got))
	if got.Reason != "" || got.PromptSurface == nil || got.PromptSurface.TurnLoadReceiptID != 7 {
		t.Fatalf("record = %+v", got)
	}
	var offered []string
	for _, tool := range got.PromptSurface.Tools {
		offered = append(offered, tool.Tool)
	}
	if !slices.Equal(offered, []string{"read", "command"}) {
		t.Fatalf("offered = %v", offered)
	}
}
