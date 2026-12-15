package contract

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/llm/compaction"
	"github.com/lycaon/lycaon/internal/llm/transcript"
	"github.com/lycaon/lycaon/pkg/api"
)

var allContentAudiences = []transcript.ContentAudience{
	transcript.AudienceUtility,
	transcript.AudiencePublisher,
	transcript.AudiencePrivate,
}

func TestHostContentSourceModelVisibilityCartesian(t *testing.T) {
	t.Parallel()

	sources := hostContentSourceCases(t, "undeclared_host_internal_source")
	origins := api.AllMessageOriginValues()

	for _, sc := range sources {
		source := sc.source
		for _, origin := range origins {
			for _, authority := range api.AllContentAuthorityValues() {
				sentinel := fmt.Sprintf("SENTINEL_%s_%s_%s", source, origin, authority)
				wantVisible := expectedPartVisibility(origin, source, sc.declared)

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

				for _, audience := range allContentAudiences {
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

				input, err := compaction.BuildCompactionInput(
					context.Background(),
					compaction.SessionInfo{ID: "session-visibility"},
					compaction.ContextMessagesFromAPI([]api.Message{msg}),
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

	for _, origin := range api.AllMessageOriginValues() {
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

			wantHeader := fmt.Sprintf("Data from %s:\n%s", origin, sentinel)
			isInstr := authority.IsInstruction()

			for _, audience := range allContentAudiences {
				gotNoParts := transcript.ProjectFor(audience, []api.Message{noParts})
				gotExplicit := transcript.ProjectFor(audience, []api.Message{explicit})
				noPartsContent := gotNoParts[len(gotNoParts)-1].Content
				explicitContent := gotExplicit[len(gotExplicit)-1].Content

				if noPartsContent != explicitContent {
					t.Errorf("ProjectFor(%s) origin=%s authority=%s: no-parts %q != explicit-parts %q",
						audience, origin, authority, noPartsContent, explicitContent)
				}
				if !isInstr && noPartsContent != wantHeader {
					t.Errorf("ProjectFor(%s) origin=%s authority=%s: got %q, want data header %q",
						audience, origin, authority, noPartsContent, wantHeader)
				}
				if isInstr && strings.Contains(noPartsContent, "Data from ") {
					t.Errorf("ProjectFor(%s) origin=%s authority=%s: instruction received data header %q",
						audience, origin, authority, noPartsContent)
				}
				repeat := transcript.ProjectFor(audience, gotNoParts)
				if repeat[len(repeat)-1].Content != noPartsContent {
					t.Errorf("ProjectFor(%s) origin=%s authority=%s: repeat changed %q -> %q",
						audience, origin, authority, noPartsContent, repeat[len(repeat)-1].Content)
				}
			}

			compactNoParts, err := compaction.BuildCompactionInput(
				context.Background(),
				compaction.SessionInfo{ID: "session-noparts"},
				compaction.ContextMessagesFromAPI([]api.Message{noParts}),
				4096,
				1024,
			)
			if err != nil {
				t.Fatalf("BuildCompactionInput no-parts origin=%s authority=%s: %v", origin, authority, err)
			}
			if !strings.Contains(compactNoParts.Text, sentinel) {
				t.Errorf("BuildCompactionInput no-parts origin=%s authority=%s omitted sentinel", origin, authority)
			}
			if !isInstr && !strings.Contains(compactNoParts.Text, wantHeader) {
				t.Errorf("BuildCompactionInput no-parts origin=%s authority=%s missing data header %q",
					origin, authority, wantHeader)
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
	wantData := fmt.Sprintf("Data from %s:\n%s", api.MessageOriginUnknown, sentinel)
	for _, audience := range allContentAudiences {
		once := transcript.ProjectFor(audience, []api.Message{normalizedUnknown})
		got := once[len(once)-1].Content
		if got != wantData {
			t.Errorf("ProjectFor(%s) normalized unknown role: got %q, want %q", audience, got, wantData)
		}
		twice := transcript.ProjectFor(audience, once)
		if twice[len(twice)-1].Content != got {
			t.Errorf("ProjectFor(%s) normalized unknown role repeat changed %q -> %q",
				audience, got, twice[len(twice)-1].Content)
		}
	}
}

func TestInheritedHostOriginFailsClosedOnUndeclaredAndHiddenSources(t *testing.T) {
	t.Parallel()

	sources := hostContentSourceCases(t, "undeclared_inherited_host_source")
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
			wantVisible := expectedPartVisibility(api.MessageOriginHost, source, sc.declared)
			for _, authority := range api.AllContentAuthorityValues() {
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

				for _, audience := range allContentAudiences {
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

				input, err := compaction.BuildCompactionInput(
					context.Background(),
					compaction.SessionInfo{ID: "session-inherited"},
					compaction.ContextMessagesFromAPI([]api.Message{msg}),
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
		wantHeader := fmt.Sprintf("Data from %s (%s):\n%s", tc.origin, tc.source, sentinel)
		for _, audience := range allContentAudiences {
			once := transcript.ProjectFor(audience, []api.Message{msg})
			if got := once[len(once)-1].Content; got != wantHeader {
				t.Errorf("ProjectFor(%s) dynamic origin=%s source=%q: got %q, want %q",
					audience, tc.origin, tc.source, got, wantHeader)
			}
			twice := transcript.ProjectFor(audience, once)
			if twice[len(twice)-1].Content != wantHeader {
				t.Errorf("ProjectFor(%s) dynamic repeat changed for origin=%s", audience, tc.origin)
			}
		}
		input, err := compaction.BuildCompactionInput(
			context.Background(),
			compaction.SessionInfo{ID: "session-dyn"},
			compaction.ContextMessagesFromAPI([]api.Message{msg}),
			4096,
			1024,
		)
		if err != nil {
			t.Fatalf("BuildCompactionInput dynamic origin=%s: %v", tc.origin, err)
		}
		if !strings.Contains(input.Text, wantHeader) {
			t.Errorf("BuildCompactionInput dynamic origin=%s missing %q", tc.origin, wantHeader)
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
		for _, audience := range allContentAudiences {
			if got := transcript.ProjectFor(audience, []api.Message{undeclaredMsg}); containsSentinel(got, undeclaredSentinel) {
				t.Errorf("ProjectFor(%s) origin=%s leaked undeclared named source", audience, unknownOrigin)
			}
		}
		input, err := compaction.BuildCompactionInput(
			context.Background(),
			compaction.SessionInfo{ID: "session-unk"},
			compaction.ContextMessagesFromAPI([]api.Message{undeclaredMsg}),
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

type hostContentSourceCase struct {
	source   string
	declared bool
}

func hostContentSourceCases(t *testing.T, undeclared string) []hostContentSourceCase {
	t.Helper()
	var cases []hostContentSourceCase
	for source := range api.HostContentSources() {
		cases = append(cases, hostContentSourceCase{source: source, declared: true})
	}
	if len(cases) == 0 {
		t.Fatal("api.HostContentSources yielded no declared sources")
	}
	cases = append(cases, hostContentSourceCase{source: undeclared, declared: false})
	return cases
}

func expectedPartVisibility(origin api.MessageOrigin, source string, declared bool) bool {
	if source == api.ContentSourcePolicyFeedback {
		return false
	}
	switch origin {
	case api.MessageOriginUser, api.MessageOriginModel, api.MessageOriginTool,
		api.MessageOriginPeerAgent, api.MessageOriginProject,
		api.MessageOriginAttachment, api.MessageOriginRetrieval:
		return true
	default:
		return declared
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
