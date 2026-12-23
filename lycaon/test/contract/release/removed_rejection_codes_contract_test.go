package contract

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"

	"github.com/Masterminds/semver/v3"

	"github.com/lycaon/lycaon/internal/authzcontext"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/messageview"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/pkg/api"
	contractcheck "github.com/lycaon/lycaon/test/contract/internal/check"
)

type releasedCodeSignature struct {
	Category string `json:"category"`
	Emit     string `json:"emit"`
	Severity string `json:"severity"`
}

// Every rejection code a published build declared and the current registry no
// longer declares stays readable in stored history. The retirement catalog
// records it, so its meaning is never reused. A tool receipt carrying it
// round-trips the store with the visibility its released category, severity
// and emit gave, and the transcript projection still describes the row. An
// authorization ledger row carrying it keeps its hash chain.
func TestRemovedReleasedRejectionCodesStayReadable(t *testing.T) {
	root := contractcheck.RepoRoot(t)
	released := releasedRejectionCodes(t, root)
	current := registryCodes(t, mustReadFile(t, filepath.Join(root, "schemas", "guidance_registry.json")))
	var removed []string
	for code := range released {
		if _, ok := current[code]; !ok {
			removed = append(removed, code)
		}
	}
	sort.Strings(removed)

	var catalog struct {
		Vocabularies map[string]map[string]json.RawMessage `json:"vocabularies"`
	}
	contractcheck.FailErr(t, "decode retirement catalog",
		json.Unmarshal(mustReadFile(t, filepath.Join(root, "schemas", "agent-public-retirements.json")), &catalog))
	for _, code := range removed {
		if _, ok := catalog.Vocabularies["rejection_codes"][code]; !ok {
			t.Errorf("released code %s was removed without a retirement record", code)
		}
	}

	ctx := t.Context()
	sqlDB := testdbfixture.Open(t, "store.db")
	testdbseed.InsertProjectRoot(t, sqlDB, testdbseed.DefaultProjectID, t.TempDir())
	st := store.NewSQL(sqlDB)
	sess, err := st.Sessions.Create(ctx, api.CreateSessionRequest{
		Posture: api.SessionPostureBuild, ProjectID: testdbseed.DefaultProjectID,
	}, testdbseed.DefaultProjectID)
	contractcheck.FailErr(t, "create session", err)

	want := map[string]api.ToolResultUiVisibility{}
	calls := make([]api.ToolCall, 0, len(removed))
	messages := []api.Message{{ID: "released-calls", Role: api.MessageRoleAssistant, Origin: api.MessageOriginModel}}
	events := authzcontext.NewSQLStore(sqlDB)
	for i, code := range removed {
		sig := released[code]
		visibility := guidance.UiVisibilityForCode(&guidance.HintConfig{HintCodes: map[string]guidance.HintEntry{code: {
			Emit:          sig.Emit,
			HintEntryRule: guidance.HintEntryRule{Category: sig.Category, Severity: sig.Severity},
		}}}, code)
		want[code] = visibility
		callID := "released-call-" + strconv.Itoa(i)
		calls = append(calls, api.ToolCall{ID: callID, Name: "command", Args: map[string]any{"command": "true"}})
		messages = append(messages, api.Message{
			ID: "released-result-" + strconv.Itoa(i), Role: api.MessageRoleTool, Origin: api.MessageOriginHost,
			Content: "Code: " + code,
			ToolResult: &api.ToolResult{
				ToolCallID: callID, Tool: "command", Outcome: api.ToolResultOutcomeRejected,
				Content: "Code: " + code, Codes: []string{code},
				Feedback: []api.ToolFeedback{{Code: code}}, UiVisibility: visibility,
			},
		})
		contractcheck.FailErr(t, "append authz event "+code, events.AppendEvent(ctx, authzcontext.Event{
			ID: "released-event-" + strconv.Itoa(i), SessionID: sess.ID,
			Action: authzcontext.EventActionToolDenied, Outcome: authzcontext.EventOutcomeDenied,
			ResolvedBy: authzcontext.ResolvedByPolicy, ToolName: "command", RejectCode: code,
		}))
	}
	messages[0].ToolCalls = calls
	contractcheck.FailErr(t, "append messages", st.Transcript.AppendMessages(ctx, sess.ID, messages...))

	stored, err := st.Transcript.GetMessages(ctx, sess.ID)
	contractcheck.FailErr(t, "read messages", err)
	read := map[string]bool{}
	for _, msg := range messageview.TranscriptMessagesWithOrigins(stored, nil) {
		result := msg.ToolResult
		if result == nil {
			continue
		}
		if len(result.Codes) != 1 {
			t.Errorf("%s: stored receipt codes = %v", msg.ID, result.Codes)
			continue
		}
		code := result.Codes[0]
		visibility, ok := want[code]
		switch {
		case !ok:
			t.Errorf("%s: stored receipt carries unexpected code %q", msg.ID, code)
		case result.UiVisibility != visibility:
			t.Errorf("%s: visibility = %q, released visibility %q", code, result.UiVisibility, visibility)
		case result.Outcome != api.ToolResultOutcomeRejected || len(result.Feedback) != 1 || result.Feedback[0].Code != code:
			t.Errorf("%s: receipt read back as outcome %q feedback %+v", code, result.Outcome, result.Feedback)
		case result.Action == nil || result.Action.Label == "":
			t.Errorf("%s: transcript projection describes no action", code)
		case !strings.Contains(msg.Content, code):
			t.Errorf("%s: transcript content lost the code: %q", code, msg.Content)
		}
		read[code] = true
	}

	ledger, err := events.ListEvents(ctx, sess.ID)
	contractcheck.FailErr(t, "read authz events", err)
	if brk := authzcontext.VerifyEvents(sess.ID, ledger); brk != nil {
		t.Errorf("authz chain over removed codes breaks: %+v", *brk)
	}
	ledgered := map[string]bool{}
	for _, event := range ledger {
		ledgered[event.RejectCode] = true
	}
	for _, code := range removed {
		if !read[code] {
			t.Errorf("%s: stored receipt was not read back", code)
		}
		if !ledgered[code] {
			t.Errorf("%s: authz ledger row was not read back", code)
		}
	}
}

// releasedRejectionCodes unions the codes every published build's registry
// declared, keeping the newest release's signature for each.
func releasedRejectionCodes(t *testing.T, root string) map[string]releasedCodeSignature {
	t.Helper()
	tags := postV1Tags(t, root)
	sort.Slice(tags, func(i, j int) bool {
		return semver.MustParse(strings.TrimPrefix(tags[i], "v")).GreaterThan(semver.MustParse(strings.TrimPrefix(tags[j], "v")))
	})
	out := map[string]releasedCodeSignature{}
	for _, tag := range tags {
		for code, sig := range registryCodes(t, gitOutput(t, root, "show", tag+":schemas/guidance_registry.json")) {
			if _, seen := out[code]; !seen {
				out[code] = sig
			}
		}
	}
	return out
}

func registryCodes(t *testing.T, raw []byte) map[string]releasedCodeSignature {
	t.Helper()
	var registry struct {
		Codes map[string]releasedCodeSignature `json:"hint_codes"`
	}
	contractcheck.FailErr(t, "decode guidance registry", json.Unmarshal(raw, &registry))
	return registry.Codes
}

func mustReadFile(t *testing.T, path string) []byte {
	t.Helper()
	raw, err := os.ReadFile(path) // #nosec G304 -- repository path
	contractcheck.FailErr(t, "read "+path, err)
	return raw
}
