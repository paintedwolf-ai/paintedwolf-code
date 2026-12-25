package compaction

import (
	"context"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/prompts/promptstest"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/llmtest"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestSessionCompactionCarriesHostRedactionOntoCheckpoint(t *testing.T) {
	guidance.SetGuidanceRenderer(promptstest.GuidanceRenderer(t))
	cfg := testCompactionConfig()
	cfg.KeepRecentMessages = 1
	cfg.ChunkTokenThreshold = 1_000_000
	msgs := []ContextMessage{
		{
			ID: "redacted", Role: string(api.MessageRoleTool),
			Content: strings.Repeat("exposed credential [REDACTED]\n", 200),
			ContextMessageProvenance: ContextMessageProvenance{
				HostSecretRedaction: api.NewHostSecretRedactionMeta([]api.RedactedSpan{{Field: "content", Start: 0, Length: 10, Kind: api.RedactionKindSecret}}),
			},
		},
		{ID: "tail", Role: string(api.MessageRoleAssistant), Content: strings.Repeat("continue\n", 200)},
	}
	c := NewSimpleCompactor(cfg, llmtest.Summarizer{Structured: SummaryFormatRequested, Text: "credential remediation remains open"})
	out, report, err := c.Compact(context.Background(), SessionInfo{ID: "s1"}, msgs, 20)
	testutil.FailErr(t, "compact redacted history", err)
	if !report.SessionCompacted || len(out) < 2 {
		t.Fatalf("compaction report/output = %+v %+v", report, out)
	}
	if out[0].HostSecretRedaction == nil || out[0].HostSecretRedaction.Occurrences() != 1 {
		t.Fatalf("checkpoint redaction provenance = %+v", out[0].HostSecretRedaction)
	}
}

func buildTestCompactionPage(t *testing.T, info SessionInfo, msgs []ContextMessage, maxTokens, maxMessageTokens int) compactionPage {
	t.Helper()
	_, rows, err := prepareContinuationSources(msgs)
	testutil.FailErr(t, "prepare compaction sources", err)
	page, err := buildCompactionPage(context.Background(), info, rows, summaryPageCursor{partNumber: 1}, maxTokens, maxMessageTokens)
	testutil.FailErr(t, "build compaction prompt", err)
	return page
}

func TestCompactionPromptLabelsHostRedactionOutsideContent(t *testing.T) {
	guidance.SetGuidanceRenderer(promptstest.GuidanceRenderer(t))
	input := buildTestCompactionPage(t, SessionInfo{ID: "s1"}, []ContextMessage{{
		Role: string(api.MessageRoleTool), Content: "token=[REDACTED]",
		ContextMessageProvenance: ContextMessageProvenance{
			HostSecretRedaction: api.NewHostSecretRedactionMeta([]api.RedactedSpan{{Field: "content", Start: 0, Length: 10, Kind: api.RedactionKindSecret}}),
		},
	}}, 8192, 512)
	prompt := input.Text
	if strings.Contains(prompt, "host_secret_references=true") {
		t.Fatalf("a removal was labeled as a reference: %q", prompt)
	}
}

func TestCompactionPromptLabelsHostReferencesApartFromRedaction(t *testing.T) {
	guidance.SetGuidanceRenderer(promptstest.GuidanceRenderer(t))
	input := buildTestCompactionPage(t, SessionInfo{ID: "s1"}, []ContextMessage{{
		Role: string(api.MessageRoleTool), Content: "token={{paintedwolf-secret:018ff2db-85f7-7f31-8da2-b9e81cd1a150}}",
		ContextMessageProvenance: ContextMessageProvenance{
			HostSecretRedaction: api.NewHostSecretRedactionMeta([]api.RedactedSpan{{
				Field: "content", Start: 6, Length: 59, Kind: api.RedactionKindManagedReference,
			}}),
		},
	}}, 8192, 512)
	if !strings.Contains(input.Text, "host_secret_references=true") || strings.Contains(input.Text, "host_secret_redaction=true") {
		t.Fatalf("compaction prompt mislabeled a reference: %q", input.Text)
	}
}

func TestCompactionPromptKeepsModelHistoryFreeOfTransportLabels(t *testing.T) {
	guidance.SetGuidanceRenderer(promptstest.GuidanceRenderer(t))
	input := buildTestCompactionPage(t, SessionInfo{ID: "s1"}, []ContextMessage{{
		Role: string(api.MessageRoleAssistant), Content: "I inspected the repository.",
	}}, 8192, 512)
	prompt := input.Text
	if !strings.Contains(prompt, "I inspected the repository.") || strings.Contains(prompt, "Data from model") {
		t.Fatalf("compaction prompt leaked model transport metadata: %q", prompt)
	}
}
