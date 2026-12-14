package compaction

import (
	"context"
	"encoding/json"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/llm/modelinfo"
	"github.com/lycaon/lycaon/internal/llm/transcript"
	"github.com/lycaon/lycaon/internal/messageview"
	"github.com/lycaon/lycaon/internal/prompts/promptstest"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/llmtest"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestCompactionRefusesRemovedSummaryFieldsAndKeepsBaseline(t *testing.T) {
	cases := map[string]string{
		"pending":     `{"facts":["observed build failure"],"completed":[],"pending":["re-run tests"],"reacquire":[]}`,
		"constraints": `{"facts":["observed build failure"],"completed":[],"reacquire":[],"constraints":["keep API stable"]}`,
		"both":        `{"facts":["observed build failure"],"completed":[],"pending":["re-run tests"],"reacquire":[],"constraints":["keep API stable"]}`,
	}
	for name, reply := range cases {
		t.Run(name, func(t *testing.T) {
			if _, err := parseCompactionSummary(reply); err == nil {
				t.Fatalf("parser accepted reply with %s", name)
			}
			c := savingsCompactor(t, continuationTestSummarizer(func(context.Context, string, string, int) (string, error) {
				return reply, nil
			}))
			rows := recordedExchange("go test ./inventory", 1)
			rows = append(rows,
				api.Message{ID: "plain-3", Ord: 3, Role: api.MessageRoleAssistant, Content: "Checked inventory."},
				api.Message{ID: "current", Ord: 4, Role: api.MessageRoleUser, Content: "Continue.", ContextPinned: true},
			)
			_, report, err := c.Compact(recallTestCtx(t), SessionInfo{ID: "s-refuse-" + name, RecallAvailable: true}, ContextMessagesFromAPI(rows), 1)
			testutil.FailErr(t, "compact with rejected reply", err)
			if !report.SessionCompacted || report.Continuation == nil {
				t.Fatalf("expected baseline compaction, got %+v", report)
			}
			record := report.Continuation
			if record.Reason != "references_only" {
				t.Fatalf("reason = %q, want references_only", record.Reason)
			}
			if len(record.Summary.Facts) != 0 || len(record.Summary.Completed) != 0 || len(record.Summary.Reacquire) != 0 {
				t.Fatalf("rejected reply leaked into summary: %+v", record.Summary)
			}
			var recorded []messageview.ContinuationSource
			for _, src := range recoverySources(record.Sources, 16) {
				if src.HasRecordedDetail() {
					recorded = append(recorded, src)
				}
			}
			if len(recorded) != 1 || recorded[0].Command != "go test ./inventory" {
				t.Fatalf("recorded sources = %+v, want 1 command source", recorded)
			}
		})
	}
}

func TestCompactionPreservesPinnedInstructionAuthorityAndThreeSummaryArrays(t *testing.T) {
	wantReply := map[string][]string{
		"facts":     {"inventory build exited 0"},
		"completed": {"ran inventory suite"},
		"reacquire": {"inventory/main.go (read#1)"},
	}
	raw, err := json.Marshal(wantReply)
	testutil.FailErr(t, "marshal controlled reply", err)

	c := savingsCompactor(t, continuationTestSummarizer(func(context.Context, string, string, int) (string, error) {
		return string(raw), nil
	}))
	instruction := "Preserve the wire format and never mutate canonical rows."
	messages := []ContextMessage{
		{ID: "old-1", Ord: 1, Role: string(api.MessageRoleAssistant), Content: strings.Repeat("Earlier build output and measurements. ", 600)},
		{
			ID:            "pinned-req",
			Ord:           2,
			Role:          string(api.MessageRoleUser),
			Content:       instruction,
			ContextPinned: true,
			ContextMessageProvenance: ContextMessageProvenance{
				Origin:    api.MessageOriginUser,
				Authority: api.ContentAuthorityUser,
				TrustTier: api.ContentTrustTierTrusted,
			},
		},
		{ID: "tail", Ord: 3, Role: string(api.MessageRoleAssistant), Content: "Ready."},
	}

	out, report, err := c.Compact(recallTestCtx(t), SessionInfo{
		ID:                  "s-authority",
		LatestUserRequestID: "pinned-req",
		RecallAvailable:     true,
	}, messages, 100)
	testutil.FailErr(t, "compact pinned instruction session", err)
	if !report.SessionCompacted || report.Continuation == nil || report.Continuation.Reason != "summarized" {
		t.Fatalf("unexpected compaction report: %+v", report)
	}

	summaryType := reflect.TypeOf(report.Continuation.Summary)
	if summaryType.NumField() != 3 {
		t.Fatalf("ContinuationSummary field count = %d, want 3", summaryType.NumField())
	}
	gotJSONTags := make([]string, 0, summaryType.NumField())
	for i := range summaryType.NumField() {
		gotJSONTags = append(gotJSONTags, summaryType.Field(i).Tag.Get("json"))
	}
	slices.Sort(gotJSONTags)
	if !slices.Equal(gotJSONTags, []string{"completed", "facts", "reacquire"}) {
		t.Fatalf("ContinuationSummary json fields = %v", gotJSONTags)
	}
	if !slices.Equal(summaryItemTexts(report.Continuation.Summary.Facts), wantReply["facts"]) ||
		!slices.Equal(summaryItemTexts(report.Continuation.Summary.Completed), wantReply["completed"]) ||
		!slices.Equal(summaryItemTexts(report.Continuation.Summary.Reacquire), wantReply["reacquire"]) {
		t.Fatalf("stored summary = %+v, want %+v", report.Continuation.Summary, wantReply)
	}

	projected := transcript.Project(ContextMessagesToAPI(out, nil))
	var foundPinned, foundRecord bool
	for _, msg := range projected {
		if msg.ID == "pinned-req" {
			foundPinned = true
			if msg.Content != instruction || msg.Authority != api.ContentAuthorityUser || msg.Origin != api.MessageOriginUser || !msg.ContextPinned {
				t.Fatalf("pinned instruction altered: %+v", msg)
			}
		}
		if messageview.IsCompactionSummary(msg.ContentParts) {
			foundRecord = true
			if msg.Authority != api.ContentAuthorityNone {
				t.Fatalf("continuation record authority = %q, want none", msg.Authority)
			}
			for _, part := range msg.ContentParts {
				if part.Authority != api.ContentAuthorityNone {
					t.Fatalf("continuation record part authority = %q, want none", part.Authority)
				}
			}
			for _, item := range []string{wantReply["facts"][0], wantReply["completed"][0], wantReply["reacquire"][0]} {
				if !strings.Contains(msg.Content, item) {
					t.Fatalf("rendered record missing %q", item)
				}
			}
		}
	}
	if !foundPinned || !foundRecord {
		t.Fatalf("foundPinned=%t foundRecord=%t", foundPinned, foundRecord)
	}
}

func TestCompactionAcceptsParaphrasedRequestInFactsAsUntrustedData(t *testing.T) {
	instruction := "Do not modify public endpoints; only update internal storage."
	reply, err := json.Marshal(map[string][]string{
		"facts":     {instruction},
		"completed": {},
		"reacquire": {},
	})
	testutil.FailErr(t, "marshal paraphrase reply", err)

	c := savingsCompactor(t, continuationTestSummarizer(func(context.Context, string, string, int) (string, error) {
		return string(reply), nil
	}))
	messages := []ContextMessage{
		{ID: "old-1", Ord: 1, Role: string(api.MessageRoleAssistant), Content: strings.Repeat("Earlier inspection output. ", 600)},
		{
			ID:            "pinned-req",
			Ord:           2,
			Role:          string(api.MessageRoleUser),
			Content:       instruction,
			ContextPinned: true,
			ContextMessageProvenance: ContextMessageProvenance{
				Origin:    api.MessageOriginUser,
				Authority: api.ContentAuthorityUser,
				TrustTier: api.ContentTrustTierTrusted,
			},
		},
		{ID: "tail", Ord: 3, Role: string(api.MessageRoleAssistant), Content: "Standing by."},
	}

	out, report, err := c.Compact(recallTestCtx(t), SessionInfo{
		ID:                  "s-paraphrase",
		LatestUserRequestID: "pinned-req",
		RecallAvailable:     true,
	}, messages, 100)
	testutil.FailErr(t, "compact with paraphrased fact", err)
	if !report.SessionCompacted || report.Continuation == nil || report.Continuation.Reason != "summarized" {
		t.Fatalf("paraphrased fact should be accepted as data: %+v", report)
	}
	if !slices.Equal(summaryItemTexts(report.Continuation.Summary.Facts), []string{instruction}) {
		t.Fatalf("facts = %v, want [%q]", report.Continuation.Summary.Facts, instruction)
	}

	projected := transcript.Project(ContextMessagesToAPI(out, nil))
	var foundPinned, foundRecord bool
	for _, msg := range projected {
		if msg.ID == "pinned-req" {
			foundPinned = true
			if msg.Content != instruction || msg.Authority != api.ContentAuthorityUser || !msg.ContextPinned {
				t.Fatalf("pinned instruction changed or lost user authority: %+v", msg)
			}
		}
		if messageview.IsCompactionSummary(msg.ContentParts) || msg.CompactionCheckpoint {
			if messageview.IsCompactionSummary(msg.ContentParts) {
				foundRecord = true
			}
			if msg.Authority == api.ContentAuthorityUser || msg.Authority != api.ContentAuthorityNone {
				t.Fatalf("compaction record carried authority %q", msg.Authority)
			}
			for _, part := range msg.ContentParts {
				if part.Authority == api.ContentAuthorityUser || part.Authority != api.ContentAuthorityNone {
					t.Fatalf("compaction record part carried authority %q", part.Authority)
				}
			}
		}
	}
	if !foundPinned || !foundRecord {
		t.Fatalf("foundPinned=%t foundRecord=%t", foundPinned, foundRecord)
	}
}

func TestCompactionRevisionChangesAndResummarizesUnchangedPageOnce(t *testing.T) {
	guidance.SetGuidanceRenderer(promptstest.GuidanceRenderer(t))
	raw, err := llmtest.SummaryJSON(strings.Repeat("A long retained fact. ", 5))
	testutil.FailErr(t, "summary fixture", err)
	summary := &chunkSummaryFixture{text: raw}
	c := savingsCompactor(t, summary)
	c.cfg.SessionMinSavingsTokens = 1

	messages := []ContextMessage{
		{ID: "old", Ord: 1, Role: "assistant", Content: strings.Repeat("previous ", 60)},
		{ID: "tail", Ord: 2, Role: "assistant", Content: "Ready."},
	}
	info := SessionInfo{ID: "s-revision"}

	prompt, err := guidance.RenderCompactionSystemPrompt(t.Context(), guidance.CompactionSessionSummarySystemRef)
	testutil.FailErr(t, "render system prompt", err)
	revItems := []messageview.ContinuationSummaryItem{{Text: "revision"}}
	record, err := renderContinuation(t.Context(), compactionSummary{Facts: revItems, Completed: revItems, Reacquire: revItems}, compactedSources(messages[:1], nil), info.RecallAvailable, 0)
	testutil.FailErr(t, "render revision record", err)
	modelRev, err := c.summaryRevision(t.Context())
	testutil.FailErr(t, "summary revision", err)
	previousRevision, err := RevisionDigest(struct {
		Version                                                        int
		Messages                                                       []ContextMessage
		Policy                                                         CompactionConfig
		Info                                                           SessionInfo
		Synthesis                                                      bool
		Prompt, Record, SummaryModel, Input, Encoding, AuthorityNotice string
	}{compactionRevision - 1, messages[:1], c.cfg, info, true, prompt, record, modelRev, "covered_prefix", modelinfo.DefaultModelContextWindows().TextEncoding(info.Model), transcript.ContentAuthorityNotice(transcript.AudienceUtility)})
	testutil.FailErr(t, "compute previous revision", err)

	currentRevision, err := c.sessionRevision(t.Context(), info, messages[:1])
	testutil.FailErr(t, "compute current revision", err)
	if currentRevision == previousRevision {
		t.Fatal("compaction revision did not change from previous revision")
	}

	memo := &attemptFixture{attempt: messageview.CompactionAttempt{Revision: previousRevision, Reason: "insufficient_savings"}}
	info.Attempts = memo

	_, first, err := c.Compact(t.Context(), info, messages, 1)
	testutil.FailErr(t, "first compact after revision change", err)
	if first.CacheHit || summary.calls != 1 || memo.attempt.Revision != currentRevision {
		t.Fatalf("first compact = %+v calls=%d memo=%+v", first, summary.calls, memo.attempt)
	}

	_, second, err := c.Compact(t.Context(), info, messages, 1)
	testutil.FailErr(t, "second compact on unchanged page", err)
	if !second.CacheHit || summary.calls != 1 {
		t.Fatalf("second compact = %+v calls=%d, want cache hit with 1 total call", second, summary.calls)
	}
}
