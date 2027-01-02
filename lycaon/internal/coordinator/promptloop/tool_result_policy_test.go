package promptloop

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/owedresults"
	"github.com/lycaon/lycaon/internal/policycode"
	storepkg "github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/session/store/storetest"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/toolstest"
	"github.com/lycaon/lycaon/internal/zstdcodec"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestOps8ToolResultPolicyControlsEveryDeliveredCapture(t *testing.T) {
	for _, block := range []bool{false, true} {
		name := "allow"
		if block {
			name = "block"
		}
		t.Run(name, func(t *testing.T) {
			reg := toolstest.NewRegistry()
			testutil.FailErr(t, "register captured tool", reg.Register("skills_read", func(_ context.Context, _ map[string]any, tctx tools.ToolContext) (string, error) {
				tctx.Effects.Out.AddShownFire(tools.ShownFire{ID: "fire"})
				return "unreviewed-secret", nil
			}))
			seen := 0
			loop := NewPromptLoopForTest(PromptLoopDeps{
				Context: ContextDeps{
					Tools: reg,
				},
				Closeout: CloseoutDeps{
					EvaluateContentAnchor: func(_ context.Context, _ *api.Session, anchor string, observation oar.ContentObservation, tool string, args map[string]any) (*guidance.Refusal, bool) {
						seen++
						if anchor != oar.AnchorContentToolResult || tool != "skills_read" || args["query"] != "observed-input" || len(observation.Segments) != 1 || !strings.Contains(observation.Segments[0].Content, "unreviewed-secret") {
							t.Fatalf("[OAR-PROF-2] incomplete result occurrence: anchor=%s tool=%s args=%v segments=%v", anchor, tool, args, observation.Segments)
						}
						if block {
							return guidance.NewRefusal(policycode.ToolArgsInvalid, "Result withheld"), true
						}
						return nil, false
					},
				},
			})
			out := loop.Batch.executeOneToolCall(t.Context(), &api.Session{ID: "session"}, "session", "", nil,
				api.ToolCall{ID: "call", Name: "skills_read", Args: map[string]any{"query": "observed-input"}},
				tools.ToolContext{
					Identity: tools.InvocationIdentity{SessionID: "session",
						Agent: "coordinator"},
				}, nil, "", api.CoordinatorRunContext{}, settings.DefaultSessionLimits(), false)
			testutil.FailErr(t, "execute tool delivery", out.endTurn)
			encoded, err := json.Marshal(out.toolMsg)
			testutil.FailErr(t, "encode delivered result", err)
			if seen != 1 || strings.Contains(string(encoded), "unreviewed-secret") == block {
				t.Fatalf("[OAR-OPS-6] result delivery ignored the policy decision: seen=%d result=%s", seen, encoded)
			}
			// A withheld result shows no subscription fire, so it closes none.
			if shown := slices.Contains(out.toolMsg.ShownEnds, owedresults.KindWatchFire.End("fire")); shown == block {
				t.Fatalf("message shows the fire = %v", shown)
			}
		})
	}
}

// shortestRecognizableFragment is this test's leak-detection floor.
const shortestRecognizableFragment = 12

// secretFragments returns prefixes and suffixes above the test floor.
func secretFragments(secret string) []string {
	var out []string
	for n := shortestRecognizableFragment; n < len(secret); n++ {
		out = append(out, secret[:n], secret[len(secret)-n:])
	}
	return out
}

// cappedToolResultWithSecretAtTheCut places the value across the inline cap.
func cappedToolResultWithSecretAtTheCut(maxBytes int) string {
	head := strings.Repeat("a", maxBytes-len(storageBoundarySecret))
	return head + storageBoundarySecret + "\n" + strings.Repeat("payload\n", 512)
}

func TestCappedToolResultLeavesNoSecretFragmentAnywhere(t *testing.T) {
	const maxBytes = 4096
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "store.db")
	sqlDB := testdbfixture.OpenPath(t, dbPath)
	testdbseed.InsertProjectRoot(t, sqlDB, testdbseed.DefaultProjectID, dir)
	sqlStore := storepkg.NewSQL(sqlDB)
	sess, err := sqlStore.Sessions.Create(context.Background(), api.CreateSessionRequest{
		Posture:   api.SessionPostureBuild,
		ProjectID: testdbseed.DefaultProjectID,
	}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)
	sess.WorkspacePath = dir

	var appended []api.Message
	loop := NewPromptLoop(PromptLoopDeps{
		Tools: ToolsDeps{
			PolicyCode: stockPolicyCode,
			DataDir:    dir,
		},
		Closeout: CloseoutDeps{
			HintConfig: loadCoordinatorTestHintConfig(t),
		},
		Projection: ProjectionDeps{
			RedactMessageForStorage: testStorageRedactor,
			AppendMessages: func(ctx context.Context, sessionID string, msgs ...api.Message) error {
				appended = append(appended, msgs...)
				return sqlStore.Transcript.AppendMessages(ctx, sessionID, msgs...)
			},
			UpdateMessage: func(ctx context.Context, sessionID, messageID string, msg api.Message) error {
				_, updateErr := storetest.ReplaceMessage(ctx, sqlStore.Transcript, sessionID, messageID, msg)
				return updateErr
			},
		},
	})

	rawContent := cappedToolResultWithSecretAtTheCut(maxBytes)
	// Verify the fixture crosses the cap.
	if !carriesSecretFragment(rawContent[:maxBytes]) {
		t.Fatal("fixture no longer cuts through the credential")
	}
	rawArgs := map[string]any{"path": ".env"}
	projection := loop.Projection.projectToolResultForStorage(context.Background(), rawContent, rawArgs)
	projected := loop.Tools.truncateToolResultForSession(
		context.Background(), "read", projection, rawContent, maxBytes, 0, sess,
	)
	if !projected.facts.HasCode(policycode.ToolOutputTruncated) || projected.facts.HostNote == "" {
		t.Fatalf("test does not exercise the inline cap: %q", projected.content[:min(len(projected.content), 200)])
	}
	assertNoSecretFragment(t, "model-visible tool result", projected.content)

	toolMsg := api.Message{
		ID:      "tool-cap-1",
		Role:    api.MessageRoleTool,
		Content: projected.content,
		ToolResult: &api.ToolResult{
			Tool:     "read",
			Content:  projected.content,
			ToolArgs: projection.args,
			Outcome:  api.ToolResultOutcomeCompleted,
		},
	}
	last := time.Time{}
	_, err = loop.Batch.persistClassifiedToolOutcome(
		context.Background(), sess.ID, sess, nil, toolCallOutcome{
			toolName: "read", toolArgs: rawArgs, toolMsg: toolMsg,
			presentation: toolPresentation{note: projected.facts.HostNote},
		}, &last, &promptLoopTurnState{},
	)
	testutil.FailErr(t, "commit capped tool result", err)
	if len(appended) != 1 || appended[0].Content != projected.content+projected.facts.HostNote {
		t.Fatal("delivery did not preserve the screened body and its notice")
	}
	for _, msg := range appended {
		assertNoSecretFragment(t, "appended transcript row", msg.Content)
		if msg.ToolResult != nil {
			assertNoSecretFragment(t, "appended tool result", msg.ToolResult.Content)
		}
	}

	var storedRows int
	testutil.FailErr(t, "count stored messages", sqlDB.QueryRowContext(context.Background(), `SELECT count(*) FROM messages`).Scan(&storedRows))
	if storedRows == 0 {
		t.Fatal("expected stored transcript row in messages table before checking secret absence")
	}
	for _, fragment := range secretFragments(storageBoundarySecret) {
		var rows int
		testutil.FailErr(t, "query transcript and FTS", sqlDB.QueryRowContext(context.Background(), `
			SELECT
				(SELECT count(*) FROM messages WHERE instr(content, ?) > 0 OR instr(tool_result_json, ?) > 0) +
				(SELECT count(*) FROM messages_fts WHERE instr(content, ?) > 0)
		`, fragment, fragment, fragment).Scan(&rows))
		if rows != 0 {
			t.Fatalf("credential fragment %q reached %d transcript or FTS rows", fragment, rows)
		}
	}

	spillPaths, err := filepath.Glob(filepath.Join(dir, "projects", testdbseed.DefaultProjectID, "tool-output", "*.txt"))
	testutil.FailErr(t, "find tool-result spill", err)
	if len(spillPaths) != 1 {
		t.Fatalf("spill files = %d want 1", len(spillPaths))
	}
	stored, err := os.ReadFile(spillPaths[0])
	testutil.FailErr(t, "read tool-result spill", err)
	spill, err := zstdcodec.Decompress(stored)
	if err != nil {
		spill = stored
	}
	for _, fragment := range secretFragments(storageBoundarySecret) {
		if bytes.Contains(spill, []byte(fragment)) {
			t.Fatalf("credential fragment %q reached the spill file %s", fragment, spillPaths[0])
		}
	}
}

func carriesSecretFragment(content string) bool {
	for _, fragment := range secretFragments(storageBoundarySecret) {
		if strings.Contains(content, fragment) {
			return true
		}
	}
	return false
}

func assertNoSecretFragment(t *testing.T, where, content string) {
	t.Helper()
	for _, fragment := range secretFragments(storageBoundarySecret) {
		if strings.Contains(content, fragment) {
			t.Fatalf("%s carries credential fragment %q", where, fragment)
		}
	}
}

func TestProgramRefusalVisibilitySharesDirectClassificationBeforeAdmission(t *testing.T) {
	hints := loadCoordinatorTestHintConfig(t)
	loop := NewPromptLoop(PromptLoopDeps{Closeout: CloseoutDeps{HintConfig: hints}, Tools: ToolsDeps{PolicyCode: stockPolicyCode}})
	cases := []struct {
		code policycode.Code
		want api.ToolResultUiVisibility
	}{
		{policycode.CommandSyntaxInvalid, api.ToolResultUiVisibilityBenign},
		{policycode.CommandOperandInvalid, api.ToolResultUiVisibilityBenign},
		{policycode.CommandNativeFormUnsupported, api.ToolResultUiVisibilityBenign},
		{policycode.ProgressMissing, api.ToolResultUiVisibilityBenign},
		{policycode.SandboxCapabilityRequestInvalid, api.ToolResultUiVisibilityBenign},
		{policycode.SurveyPathEscape, api.ToolResultUiVisibilityBenign},
		{policycode.ToolArgsInvalid, api.ToolResultUiVisibilityBenign},
		{policycode.ApprovalDenied, api.ToolResultUiVisibilityNormal},
		{policycode.ApprovalExpired, api.ToolResultUiVisibilityNormal},
		{policycode.ApprovalCanceled, api.ToolResultUiVisibilityNormal},
		{policycode.ApprovalRuleDenied, api.ToolResultUiVisibilityNormal},
	}
	for _, name := range []string{"command"} {
		t.Run(name, func(t *testing.T) {
			for _, tc := range cases {
				t.Run(tc.code.String(), func(t *testing.T) {
					const content = `{"state":"rejected","completed_effects":0,"uncertain_effects":0}`
					call := api.ToolCall{ID: "call", Name: name}
					direct := guidance.ComposeToolResult(content, guidance.ToolResultFacts{}.WithCode(tc.code))
					if direct.UiVisibility != tc.want {
						t.Fatalf("direct visibility = %s, want %s", direct.UiVisibility, tc.want)
					}
					out := &tools.ToolInvocationOut{ProgramRefusal: &tools.ProgramRefusalVisibility{Code: tc.code.String(), BeforeAdmission: true}}
					assertVisibility := func(want api.ToolResultUiVisibility) {
						t.Helper()
						run := toolInvocation{content: content, captures: toolCapturesFrom(tools.ToolContext{Effects: tools.InvocationEffects{Out: out}})}
						msg := loop.Tools.composeToolResultMessage(t.Context(), nil, "session", call, "assistant", api.MessageOriginTool, &run)
						if msg.ToolResult.UiVisibility != want || msg.Content != content || len(msg.ToolResult.Codes) != 0 {
							t.Fatalf("tool result = %+v, want visibility %s", msg.ToolResult, want)
						}
					}
					assertVisibility(tc.want)
					out.ProgramRefusal.BeforeAdmission = false
					assertVisibility(api.ToolResultUiVisibilityNormal)
					out.ProgramRefusal.BeforeAdmission = true
					out.MarkProgramProgressPublished()
					assertVisibility(api.ToolResultUiVisibilityNormal)
				})
			}
		})
	}
}
