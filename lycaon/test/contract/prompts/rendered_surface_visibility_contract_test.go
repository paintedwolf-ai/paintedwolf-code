package contract

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/lycaon/lycaon/internal/llm/compaction"
	"github.com/lycaon/lycaon/internal/llm/transcript"
	"github.com/lycaon/lycaon/internal/messageview"
	"github.com/lycaon/lycaon/internal/testutil/enumvalues"
	"github.com/lycaon/lycaon/internal/testutil/llmtest"
	"github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/pkg/testcorpus"
	contractcheck "github.com/lycaon/lycaon/test/contract/internal/check"
	"gopkg.in/yaml.v3"
)

var loadContentAudiences = sync.OnceValues(enumvalues.Of[transcript.ContentAudience])

func projectionAudiences(t *testing.T) []transcript.ContentAudience {
	t.Helper()
	values, err := loadContentAudiences()
	contractcheck.FailErr(t, "load typed content audiences", err)
	return testcorpus.RequireNonEmpty(t, "content audiences", values)
}

// Read the wire declaration independently of IsInstruction, which controls
// the production projection for both explicit and inferred message parts.
func declaredInstructionAuthority(t *testing.T) map[api.ContentAuthority]bool {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(contractcheck.RepoRoot(t), "docs", "openapi", "vocab", "ContentAuthority.yaml"))
	contractcheck.FailErr(t, "read content authority", err)
	var declaration struct {
		Values []struct {
			ID     api.ContentAuthority `yaml:"id"`
			Groups []string             `yaml:"groups"`
		} `yaml:"values"`
	}
	contractcheck.FailErr(t, "decode content authority", yaml.Unmarshal(raw, &declaration))
	instruction := make(map[api.ContentAuthority]bool)
	grants := 0
	for _, row := range declaration.Values {
		if _, duplicate := instruction[row.ID]; duplicate || row.ID == "" {
			t.Fatalf("invalid authority declaration %q", row.ID)
		}
		instruction[row.ID] = slices.Contains(row.Groups, "instruction")
		if instruction[row.ID] {
			grants++
		}
	}
	if grants == 0 || grants == len(instruction) || len(instruction) != len(api.AllContentAuthorityValues()) {
		t.Fatalf("need matching live instructions and data authorities, got %v", instruction)
	}
	for _, authority := range api.AllContentAuthorityValues() {
		if _, ok := instruction[authority]; !ok {
			t.Fatalf("undeclared generated authority %q", authority)
		}
	}
	return instruction
}

func assertDataFrame(t *testing.T, text string, origin api.MessageOrigin, source, body string) {
	t.Helper()
	header, payload, ok := strings.Cut(text, "\n")
	if !ok || payload != body || !strings.Contains(header, string(origin)) || (source != "" && !strings.Contains(header, source)) {
		t.Fatalf("expected a single provenance line for %s %q and the unchanged body, got %q", origin, source, text)
	}
}

func TestHostContentSourceModelVisibilityCartesian(t *testing.T) {
	t.Parallel()
	audiences := projectionAudiences(t)

	sources := hostContentSourceCases(t, "undeclared_host_internal_source")
	origins := testcorpus.RequireNonEmpty(t, "message origins", api.AllMessageOriginValues())
	authorities := testcorpus.RequireNonEmpty(t, "content authorities", api.AllContentAuthorityValues())

	for _, sc := range sources {
		source := sc.source
		for _, origin := range origins {
			for _, authority := range authorities {
				sentinel := fmt.Sprintf("SENTINEL_%s_%s_%s", source, origin, authority)
				wantVisible := expectedPartVisibility(origin, source, sc.visible)

				msg := api.Message{
					ID:        "msg-1",
					Role:      api.MessageRoleUser,
					Origin:    origin,
					Authority: authority,
					TrustTier: api.ContentTrustTierTrusted,
					ContentParts: []api.MessageContentPart{{
						Content:   sentinel,
						Origin:    origin,
						Authority: authority,
						TrustTier: api.ContentTrustTierTrusted,
						Source:    source,
					}},
				}

				for _, audience := range audiences {
					once := transcript.ProjectFor(audience, []api.Message{msg})
					gotOnce := containsSentinel(once, sentinel)
					if gotOnce != wantVisible {
						t.Errorf("ProjectFor(%s) source=%q origin=%s authority=%s: visible=%v, want %v",
							audience, source, origin, authority, gotOnce, wantVisible)
					}
					twice := transcript.ProjectFor(audience, once)
					if gotTwice := containsSentinel(twice, sentinel); gotTwice != wantVisible {
						t.Errorf("ProjectFor(%s) repeat source=%q origin=%s authority=%s: visible=%v, want %v",
							audience, source, origin, authority, gotTwice, wantVisible)
					}
					if once[len(once)-1].Content != twice[len(twice)-1].Content {
						t.Errorf("ProjectFor(%s) not idempotent source=%q origin=%s authority=%s",
							audience, source, origin, authority)
					}
				}

				input, err := buildCompactionInputForVisibilityTest(
					context.Background(),
					compaction.SessionInfo{ID: "session-visibility"},
					[]api.Message{msg},
					4096,
					1024,
				)
				if err != nil {
					t.Fatalf("BuildCompactionInput source=%q origin=%s authority=%s: %v",
						source, origin, authority, err)
				}
				if gotCompact := strings.Contains(input.Text, sentinel); gotCompact != wantVisible {
					t.Errorf("BuildCompactionInput source=%q origin=%s authority=%s: visible=%v, want %v",
						source, origin, authority, gotCompact, wantVisible)
				}
			}
		}
	}
}

func TestNoPartsMatchesExplicitPartsAndRoutesUnknownAuthorityAsData(t *testing.T) {
	t.Parallel()
	audiences := projectionAudiences(t)

	instructions := declaredInstructionAuthority(t)
	for _, origin := range testcorpus.RequireNonEmpty(t, "message origins", api.AllMessageOriginValues()) {
		for _, authority := range api.AllContentAuthorityValues() {
			sentinel := fmt.Sprintf("NOPARTS_%s_%s", origin, authority)
			noParts := api.Message{
				ID:        "noparts",
				Role:      api.MessageRoleUser,
				Content:   sentinel,
				Origin:    origin,
				Authority: authority,
				TrustTier: api.ContentTrustTierTrusted,
			}
			explicit := api.Message{
				ID:        "explicit",
				Role:      api.MessageRoleUser,
				Origin:    origin,
				Authority: authority,
				TrustTier: api.ContentTrustTierTrusted,
				ContentParts: []api.MessageContentPart{{
					Content:   sentinel,
					Origin:    origin,
					Authority: authority,
					TrustTier: api.ContentTrustTierTrusted,
				}},
			}

			isInstr := instructions[authority]
			var liveBody string

			for _, audience := range audiences {
				gotNoParts := transcript.ProjectFor(audience, []api.Message{noParts})
				gotExplicit := transcript.ProjectFor(audience, []api.Message{explicit})
				noPartsContent := gotNoParts[len(gotNoParts)-1].Content
				explicitContent := gotExplicit[len(gotExplicit)-1].Content

				if noPartsContent != explicitContent {
					t.Errorf("ProjectFor(%s) origin=%s authority=%s: no-parts %q != explicit-parts %q",
						audience, origin, authority, noPartsContent, explicitContent)
				}
				if !isInstr {
					assertDataFrame(t, noPartsContent, origin, "", sentinel)
				} else if noPartsContent != sentinel {
					t.Errorf("ProjectFor(%s) origin=%s authority=%s: instruction payload changed", audience, origin, authority)
				}
				if liveBody != "" && noPartsContent != liveBody {
					t.Errorf("audience %s changed the payload for %s/%s", audience, origin, authority)
				}
				liveBody = noPartsContent
				repeat := transcript.ProjectFor(audience, gotNoParts)
				if repeat[len(repeat)-1].Content != noPartsContent {
					t.Errorf("ProjectFor(%s) origin=%s authority=%s: repeat changed %q -> %q",
						audience, origin, authority, noPartsContent, repeat[len(repeat)-1].Content)
				}
			}

			compactNoParts, err := buildCompactionInputForVisibilityTest(
				context.Background(),
				compaction.SessionInfo{ID: "session-noparts"},
				[]api.Message{noParts},
				4096,
				1024,
			)
			if err != nil {
				t.Fatalf("BuildCompactionInput no-parts origin=%s authority=%s: %v", origin, authority, err)
			}
			if !strings.Contains(compactNoParts.Text, sentinel) {
				t.Errorf("BuildCompactionInput no-parts origin=%s authority=%s omitted sentinel", origin, authority)
			}
			if !isInstr && !strings.Contains(compactNoParts.Text, liveBody) {
				t.Errorf("BuildCompactionInput no-parts origin=%s authority=%s lost live data framing %q",
					origin, authority, liveBody)
			}
		}
	}

	// Normalized unknown authority (e.g. unrecognized role with no parts) must also
	// project as data rather than raw instruction text, and stay idempotent.
	sentinel := "NORMALIZED_UNKNOWN_ROLE_SENTINEL"
	normalizedUnknown := api.Message{
		ID:      "unknown-role",
		Role:    api.MessageRole("unrecognized_role"),
		Content: sentinel,
	}
	for _, audience := range audiences {
		once := transcript.ProjectFor(audience, []api.Message{normalizedUnknown})
		got := once[len(once)-1].Content
		assertDataFrame(t, got, api.MessageOriginUnknown, "", sentinel)
		twice := transcript.ProjectFor(audience, once)
		if twice[len(twice)-1].Content != got {
			t.Errorf("ProjectFor(%s) normalized unknown role repeat changed %q -> %q",
				audience, got, twice[len(twice)-1].Content)
		}
	}
}

func TestInheritedHostOriginFailsClosedOnUndeclaredAndHiddenSources(t *testing.T) {
	t.Parallel()
	audiences := projectionAudiences(t)

	sources := hostContentSourceCases(t, "undeclared_inherited_host_source")
	authorities := testcorpus.RequireNonEmpty(t, "content authorities", api.AllContentAuthorityValues())
	hostEnvelopes := []struct {
		name       string
		role       api.MessageRole
		visibility api.MessageVisibility
		origin     api.MessageOrigin
	}{
		{name: "explicit_host", role: api.MessageRoleUser, origin: api.MessageOriginHost},
		{name: "system_role_default", role: api.MessageRoleSystem},
		{name: "internal_user_default", role: api.MessageRoleUser, visibility: api.MessageVisibilityInternal},
	}

	for _, env := range hostEnvelopes {
		for _, sc := range sources {
			source := sc.source
			wantVisible := expectedPartVisibility(api.MessageOriginHost, source, sc.visible)
			for _, authority := range authorities {
				sentinel := fmt.Sprintf("INHERITED_%s_%s_%s", env.name, source, authority)
				msg := api.Message{
					ID:         "inherited-1",
					Role:       env.role,
					Visibility: env.visibility,
					Origin:     env.origin,
					Authority:  authority,
					// Part omits Origin so NormalizeMessageProvenance inherits host.
					ContentParts: []api.MessageContentPart{{
						Content:   sentinel,
						Authority: authority,
						Source:    source,
					}},
				}

				for _, audience := range audiences {
					once := transcript.ProjectFor(audience, []api.Message{msg})
					if got := containsSentinel(once, sentinel); got != wantVisible {
						t.Errorf("ProjectFor(%s) envelope=%s source=%q authority=%s: visible=%v, want %v",
							audience, env.name, source, authority, got, wantVisible)
					}
					twice := transcript.ProjectFor(audience, once)
					if got := containsSentinel(twice, sentinel); got != wantVisible {
						t.Errorf("ProjectFor(%s) repeat envelope=%s source=%q authority=%s: visible=%v, want %v",
							audience, env.name, source, authority, got, wantVisible)
					}
				}

				input, err := buildCompactionInputForVisibilityTest(
					context.Background(),
					compaction.SessionInfo{ID: "session-inherited"},
					[]api.Message{msg},
					4096,
					1024,
				)
				if err != nil {
					t.Fatalf("BuildCompactionInput envelope=%s source=%q authority=%s: %v",
						env.name, source, authority, err)
				}
				if got := strings.Contains(input.Text, sentinel); got != wantVisible {
					t.Errorf("BuildCompactionInput envelope=%s source=%q authority=%s: visible=%v, want %v",
						env.name, source, authority, got, wantVisible)
				}
			}
		}
	}
}

func TestDynamicNonHostSourcesAndUnknownOriginsThroughLiveAndCompactionPaths(t *testing.T) {
	t.Parallel()
	audiences := projectionAudiences(t)

	// Dynamic identifiers on known non-host origins stay open and data-framed.
	for _, tc := range []struct {
		origin api.MessageOrigin
		source string
	}{
		{api.MessageOriginAttachment, "notes/design spec.md"},
		{api.MessageOriginRetrieval, "src/internal/example.go"},
		{api.MessageOriginTool, "custom_mcp_output"},
		{api.MessageOriginPeerAgent, "worker-leg-2"},
	} {
		sentinel := fmt.Sprintf("DYN_%s_%s", tc.origin, tc.source)
		msg := api.Message{
			ID:        "dyn-1",
			Role:      api.MessageRoleUser,
			Origin:    tc.origin,
			Authority: api.ContentAuthorityNone,
			TrustTier: api.ContentTrustTierUntrusted,
			ContentParts: []api.MessageContentPart{{
				Content:   sentinel,
				Origin:    tc.origin,
				Authority: api.ContentAuthorityNone,
				TrustTier: api.ContentTrustTierUntrusted,
				Source:    tc.source,
			}},
		}
		var liveBody string
		for _, audience := range audiences {
			once := transcript.ProjectFor(audience, []api.Message{msg})
			if liveBody != "" && once[len(once)-1].Content != liveBody {
				t.Errorf("audience %s changed the payload for %s", audience, tc.origin)
			}
			liveBody = once[len(once)-1].Content
			assertDataFrame(t, liveBody, tc.origin, tc.source, sentinel)
			twice := transcript.ProjectFor(audience, once)
			if twice[len(twice)-1].Content != liveBody {
				t.Errorf("ProjectFor(%s) dynamic repeat changed for origin=%s", audience, tc.origin)
			}
		}
		input, err := buildCompactionInputForVisibilityTest(
			context.Background(),
			compaction.SessionInfo{ID: "session-dyn"},
			[]api.Message{msg},
			4096,
			1024,
		)
		if err != nil {
			t.Fatalf("BuildCompactionInput dynamic origin=%s: %v", tc.origin, err)
		}
		if !strings.Contains(input.Text, liveBody) {
			t.Errorf("BuildCompactionInput dynamic origin=%s missing %q", tc.origin, liveBody)
		}
	}

	// Unrecognized origins with undeclared named sources fail closed in both paths,
	// while empty-source parts remain framed as data.
	for _, unknownOrigin := range []api.MessageOrigin{api.MessageOriginUnknown, api.MessageOrigin("unrecognized_origin")} {
		undeclaredSentinel := fmt.Sprintf("UNKNOWN_ORIGIN_UNDECLARED_%s", unknownOrigin)
		undeclaredMsg := api.Message{
			ID:        "unk-1",
			Role:      api.MessageRoleUser,
			Origin:    unknownOrigin,
			Authority: api.ContentAuthorityNone,
			ContentParts: []api.MessageContentPart{{
				Content:   undeclaredSentinel,
				Origin:    unknownOrigin,
				Authority: api.ContentAuthorityNone,
				Source:    "undeclared_unknown_origin_source",
			}},
		}
		for _, audience := range audiences {
			if got := transcript.ProjectFor(audience, []api.Message{undeclaredMsg}); containsSentinel(got, undeclaredSentinel) {
				t.Errorf("ProjectFor(%s) origin=%s leaked undeclared named source", audience, unknownOrigin)
			}
		}
		input, err := buildCompactionInputForVisibilityTest(
			context.Background(),
			compaction.SessionInfo{ID: "session-unk"},
			[]api.Message{undeclaredMsg},
			4096,
			1024,
		)
		if err != nil {
			t.Fatalf("BuildCompactionInput origin=%s: %v", unknownOrigin, err)
		}
		if strings.Contains(input.Text, undeclaredSentinel) {
			t.Errorf("BuildCompactionInput origin=%s leaked undeclared named source", unknownOrigin)
		}
	}
}

type captureCompactionSummarizer struct {
	prompts []string
}

func (c *captureCompactionSummarizer) Summarize(ctx context.Context, system, user string, budget int) (string, error) {
	c.prompts = append(c.prompts, user)
	fixture := llmtest.Summarizer{Structured: compaction.SummaryFormatRequested}
	return fixture.Summarize(ctx, system, user, budget)
}

type capturedCompactionInput struct {
	Text string
}

func buildCompactionInputForVisibilityTest(
	ctx context.Context,
	info compaction.SessionInfo,
	msgs []api.Message,
	maxTokens int,
	maxMessageTokens int,
) (capturedCompactionInput, error) {
	cfg := compaction.DefaultCompactionConfig()
	cfg.SummaryInputTokens = maxTokens
	cfg.SummaryMessageTokens = maxMessageTokens
	capture := &captureCompactionSummarizer{}
	baseline := &messageview.Continuation{
		Format:     messageview.ContinuationFormat,
		ThroughOrd: int64(len(msgs)),
		Reason:     messageview.ContinuationReasonReferencesOnly,
	}
	for i, m := range msgs {
		ord := m.Ord
		if ord == 0 {
			ord = int64(i + 1)
			msgs[i].Ord = ord
		}
		baseline.Sources = append(baseline.Sources, messageview.ContinuationSource{
			MessageID:   m.ID,
			Ord:         ord,
			Disposition: messageview.ContinuationSourceReference,
		})
	}
	_, err := compaction.NewSimpleCompactor(cfg, capture).EnrichContinuation(ctx, info, msgs, baseline, nil)
	return capturedCompactionInput{Text: strings.Join(capture.prompts, "\n")}, err
}

type hostContentSourceCase struct {
	source  string
	visible bool
}

func hostContentSourceCases(t *testing.T, undeclared string) []hostContentSourceCase {
	t.Helper()
	var cases []hostContentSourceCase
	var exposed, hidden bool
	for source, visible := range api.HostContentSources() {
		if source == undeclared || source == "" {
			t.Fatalf("invalid or conflicting declared host source %q", source)
		}
		exposed = exposed || visible
		hidden = hidden || !visible
		cases = append(cases, hostContentSourceCase{source: source, visible: visible})
	}
	if !exposed || !hidden {
		t.Fatal("model visibility requires both exposed and hidden sources")
	}
	cases = append(cases, hostContentSourceCase{source: undeclared})
	return cases
}

func expectedPartVisibility(origin api.MessageOrigin, source string, visible bool) bool {
	if source == api.ContentSourcePolicyFeedback {
		return false
	}
	switch origin {
	case api.MessageOriginUser, api.MessageOriginModel, api.MessageOriginTool,
		api.MessageOriginPeerAgent, api.MessageOriginProject,
		api.MessageOriginAttachment, api.MessageOriginRetrieval:
		return true
	default:
		return visible
	}
}

func containsSentinel(messages []api.Message, sentinel string) bool {
	for _, msg := range messages {
		if strings.Contains(msg.Content, sentinel) {
			return true
		}
	}
	return false
}
