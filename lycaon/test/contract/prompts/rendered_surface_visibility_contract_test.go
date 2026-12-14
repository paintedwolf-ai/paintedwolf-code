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

var (
	allContentAuthorities = []api.ContentAuthority{
		api.ContentAuthoritySystem,
		api.ContentAuthorityDeveloper,
		api.ContentAuthorityUser,
		api.ContentAuthorityNone,
		api.ContentAuthorityUnknown,
	}
	allContentAudiences = []transcript.ContentAudience{
		transcript.AudienceUtility,
		transcript.AudiencePublisher,
		transcript.AudiencePrivate,
	}
)

func TestHostContentSourceModelVisibilityCartesian(t *testing.T) {
	t.Parallel()

	specs := append(api.AllHostContentSources(), api.HostContentSourceSpec{
		Source:       "undeclared_host_internal_source",
		ModelVisible: false,
	})
	origins := api.AllMessageOriginValues()

	for _, spec := range specs {
		for _, origin := range origins {
			for _, authority := range allContentAuthorities {
				sentinel := fmt.Sprintf("SENTINEL_%s_%s_%s", spec.Source, origin, authority)
				wantVisible := expectedPartVisibility(origin, spec)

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
						Source:    spec.Source,
					}},
				}

				for _, audience := range allContentAudiences {
					once := transcript.ProjectFor(audience, []api.Message{msg})
					gotOnce := containsSentinel(once, sentinel)
					if gotOnce != wantVisible {
						t.Errorf("ProjectFor(%s) source=%q origin=%s authority=%s: visible=%v, want %v",
							audience, spec.Source, origin, authority, gotOnce, wantVisible)
					}
					twice := transcript.ProjectFor(audience, once)
					if gotTwice := containsSentinel(twice, sentinel); gotTwice != wantVisible {
						t.Errorf("ProjectFor(%s) repeat source=%q origin=%s authority=%s: visible=%v, want %v",
							audience, spec.Source, origin, authority, gotTwice, wantVisible)
					}
					if once[len(once)-1].Content != twice[len(twice)-1].Content {
						t.Errorf("ProjectFor(%s) not idempotent source=%q origin=%s authority=%s",
							audience, spec.Source, origin, authority)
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
						spec.Source, origin, authority, err)
				}
				if gotCompact := strings.Contains(input.Text, sentinel); gotCompact != wantVisible {
					t.Errorf("BuildCompactionInput source=%q origin=%s authority=%s: visible=%v, want %v",
						spec.Source, origin, authority, gotCompact, wantVisible)
				}
			}
		}
	}
}

func TestNoPartsMatchesExplicitPartsAndRoutesUnknownAuthorityAsData(t *testing.T) {
	t.Parallel()

	for _, origin := range api.AllMessageOriginValues() {
		for _, authority := range allContentAuthorities {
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
			isInstr := isInstructionAuthority(authority)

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

	specs := append(api.AllHostContentSources(), api.HostContentSourceSpec{
		Source:       "undeclared_inherited_host_source",
		ModelVisible: false,
	})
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
		for _, spec := range specs {
			for _, authority := range allContentAuthorities {
				sentinel := fmt.Sprintf("INHERITED_%s_%s_%s", env.name, spec.Source, authority)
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
						Source:    spec.Source,
					}},
				}

				for _, audience := range allContentAudiences {
					once := transcript.ProjectFor(audience, []api.Message{msg})
					if got := containsSentinel(once, sentinel); got != spec.ModelVisible {
						t.Errorf("ProjectFor(%s) envelope=%s source=%q authority=%s: visible=%v, want %v",
							audience, env.name, spec.Source, authority, got, spec.ModelVisible)
					}
					twice := transcript.ProjectFor(audience, once)
					if got := containsSentinel(twice, sentinel); got != spec.ModelVisible {
						t.Errorf("ProjectFor(%s) repeat envelope=%s source=%q authority=%s: visible=%v, want %v",
							audience, env.name, spec.Source, authority, got, spec.ModelVisible)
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
						env.name, spec.Source, authority, err)
				}
				if got := strings.Contains(input.Text, sentinel); got != spec.ModelVisible {
					t.Errorf("BuildCompactionInput envelope=%s source=%q authority=%s: visible=%v, want %v",
						env.name, spec.Source, authority, got, spec.ModelVisible)
				}
			}
		}
	}
}

func isInstructionAuthority(authority api.ContentAuthority) bool {
	switch authority {
	case api.ContentAuthoritySystem, api.ContentAuthorityDeveloper, api.ContentAuthorityUser:
		return true
	default:
		return false
	}
}

func expectedPartVisibility(origin api.MessageOrigin, spec api.HostContentSourceSpec) bool {
	if origin == api.MessageOriginHost {
		return spec.ModelVisible
	}
	return spec.Source != api.ContentSourcePolicyFeedback
}

func containsSentinel(messages []api.Message, sentinel string) bool {
	for _, msg := range messages {
		if strings.Contains(msg.Content, sentinel) {
			return true
		}
	}
	return false
}
