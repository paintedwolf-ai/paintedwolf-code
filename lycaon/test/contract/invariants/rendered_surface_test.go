package invariants_test

import (
	"testing"

	contractcheck "github.com/lycaon/lycaon/test/contract/internal/check"
	"github.com/lycaon/lycaon/test/contract/invariants"
	"github.com/lycaon/lycaon/test/contract/invariants/invariantstest"
	"github.com/lycaon/lycaon/test/contract/invariants/renderedsurface"
)

func TestRenderedSurfaceInvariants(t *testing.T) {
	corpus, err := invariants.Shared()
	contractcheck.FailErr(t, "invariants.Shared failed", err)
	for _, rule := range renderedsurface.Family.Invariants {
		t.Run(rule.Name, func(t *testing.T) {
			if res := invariants.Evaluate(corpus, rule); res.Failed() {
				t.Fatalf("%s/%s failed:\n%s", renderedsurface.Family.Name, rule.Name, res)
			}
		})
	}
}

func TestRenderedSurfaceInvariantFixtures(t *testing.T) {
	t.Parallel()

	sourceRule := invariantstest.Bare(invariantstest.Rule(t, renderedsurface.Family, "host-content-sources-are-declared"))
	projectedRule := invariantstest.Bare(invariantstest.Rule(t, renderedsurface.Family, "model-projected-writers-are-scoped"))

	base := map[string]string{
		"lycaon/pkg/api/types.go": `package api
type MessageOrigin string
type MessageRole string
type MessageVisibility string
const (
	MessageOriginHost       MessageOrigin = "host"
	MessageOriginAttachment MessageOrigin = "attachment"
	MessageOriginRetrieval  MessageOrigin = "retrieval"
	MessageRoleSystem       MessageRole   = "system"
	MessageVisibilityInternal MessageVisibility = "internal"
)
type MessageContentPart struct {
	Content string
	Origin  MessageOrigin
	Source  string
}
type Message struct {
	Role           MessageRole
	Visibility     MessageVisibility
	Origin         MessageOrigin
	ContentParts   []MessageContentPart
	ModelProjected bool
}
`,
		"lycaon/pkg/api/content_sources.go": `package api
type HostContentSourceSpec struct {
	Source       string
	ModelVisible bool
}
const (
	ContentSourceExecutionState = "execution_state"
	ContentSourcePolicyFeedback = "policy_feedback"
)
var hostContentSources = []HostContentSourceSpec{
	{Source: ContentSourceExecutionState, ModelVisible: true},
	{Source: ContentSourcePolicyFeedback, ModelVisible: false},
}
func AllHostContentSources() []HostContentSourceSpec { return hostContentSources }
func HostContentSourceModelVisible(s string) bool { return s == ContentSourceExecutionState }
`,
		"lycaon/internal/llm/transcript/content_provenance.go": `package transcript
import "github.com/lycaon/lycaon/pkg/api"
func ProjectFor(msgs []api.Message) []api.Message {
	for i := range msgs {
		msgs[i].ModelProjected = true
	}
	return msgs
}
func ProjectContentParts(parts []api.MessageContentPart) string { return "" }
`,
		"lycaon/internal/impostor/impostor.go": `package impostor
const ContentSourceExecutionState = "execution_state"
`,
		"lycaon/internal/caller/caller.go": `package caller
import (
	"github.com/lycaon/lycaon/pkg/api"
	wire "github.com/lycaon/lycaon/pkg/api"
)
func Clean(filename string) []api.MessageContentPart {
	p := api.MessageContentPart{Origin: api.MessageOriginAttachment}
	p.Source = filename
	return []api.MessageContentPart{
		{Origin: api.MessageOriginHost, Source: api.ContentSourceExecutionState},
		{Origin: wire.MessageOriginHost, Source: wire.ContentSourcePolicyFeedback},
		{Origin: api.MessageOriginRetrieval, Source: filename},
		p,
	}
}
`,
	}

	cases := []struct {
		name      string
		rule      invariants.Invariant
		files     map[string]string
		want      invariantstest.Outcome
		wantCount int
	}{
		{
			name:  "clean_direct_alias_and_non_host_dynamic",
			rule:  sourceRule,
			files: base,
			want:  invariantstest.Passes,
		},
		{
			name: "bare_host_source_literal_violates",
			rule: sourceRule,
			files: invariantstest.With(base, map[string]string{
				"lycaon/internal/caller/bad.go": `package caller
import "github.com/lycaon/lycaon/pkg/api"
func Bad() api.MessageContentPart {
	return api.MessageContentPart{Origin: api.MessageOriginHost, Source: "execution_state"}
}
`,
			}),
			want:      invariantstest.Violates,
			wantCount: 1,
		},
		{
			name: "impostor_same_name_constant_violates",
			rule: sourceRule,
			files: invariantstest.With(base, map[string]string{
				"lycaon/internal/caller/bad.go": `package caller
import (
	"github.com/lycaon/lycaon/internal/impostor"
	"github.com/lycaon/lycaon/pkg/api"
)
func Bad() api.MessageContentPart {
	return api.MessageContentPart{Origin: api.MessageOriginHost, Source: impostor.ContentSourceExecutionState}
}
`,
			}),
			want:      invariantstest.Violates,
			wantCount: 1,
		},
		{
			name: "local_same_name_constant_violates",
			rule: sourceRule,
			files: invariantstest.With(base, map[string]string{
				"lycaon/internal/caller/bad.go": `package caller
import "github.com/lycaon/lycaon/pkg/api"
const ContentSourceExecutionState = "execution_state"
func Bad() api.MessageContentPart {
	return api.MessageContentPart{Origin: api.MessageOriginHost, Source: ContentSourceExecutionState}
}
`,
			}),
			want:      invariantstest.Violates,
			wantCount: 1,
		},
		{
			name: "dynamic_source_on_host_part_violates",
			rule: sourceRule,
			files: invariantstest.With(base, map[string]string{
				"lycaon/internal/caller/bad.go": `package caller
import "github.com/lycaon/lycaon/pkg/api"
func Bad(dyn string) api.MessageContentPart {
	return api.MessageContentPart{Origin: api.MessageOriginHost, Source: dyn}
}
`,
			}),
			want:      invariantstest.Violates,
			wantCount: 1,
		},
		{
			name: "inherited_host_origin_bare_source_violates",
			rule: sourceRule,
			files: invariantstest.With(base, map[string]string{
				"lycaon/internal/caller/bad.go": `package caller
import "github.com/lycaon/lycaon/pkg/api"
func Bad() api.Message {
	return api.Message{
		Role: api.MessageRoleSystem,
		ContentParts: []api.MessageContentPart{{Source: "hidden_host"}},
	}
}
`,
			}),
			want:      invariantstest.Violates,
			wantCount: 1,
		},
		{
			name: "assignment_bypass_literal_and_impostor_violate",
			rule: sourceRule,
			files: invariantstest.With(base, map[string]string{
				"lycaon/internal/caller/bad.go": `package caller
import (
	"github.com/lycaon/lycaon/internal/impostor"
	"github.com/lycaon/lycaon/pkg/api"
)
func Bad(p *api.MessageContentPart) {
	p.Source = "hidden_host"
	p.Source = impostor.ContentSourceExecutionState
}
`,
			}),
			want:      invariantstest.Violates,
			wantCount: 2,
		},
		{
			name: "renamed_anchor_fails_closed",
			rule: sourceRule,
			files: invariantstest.With(base, map[string]string{
				"lycaon/pkg/api/content_sources.go": `package api
const ContentSourceExecutionState = "execution_state"
func RenamedSources() []string { return nil }
func HostContentSourceModelVisible(s string) bool { return false }
`,
			}),
			want: invariantstest.MissesAnchor,
		},
		{
			name:  "empty_corpus_fails_closed",
			rule:  sourceRule,
			files: nil,
			want:  invariantstest.Fails,
		},
		{
			name:  "model_projected_clean",
			rule:  projectedRule,
			files: base,
			want:  invariantstest.Passes,
		},
		{
			name: "model_projected_literal_and_assign_via_alias_violate",
			rule: projectedRule,
			files: invariantstest.With(base, map[string]string{
				"lycaon/internal/caller/bad.go": `package caller
import wire "github.com/lycaon/lycaon/pkg/api"
func Bad() wire.Message {
	m := wire.Message{ModelProjected: true}
	m.ModelProjected = true
	return m
}
`,
			}),
			want:      invariantstest.Violates,
			wantCount: 2,
		},
		{
			name: "unrelated_struct_model_projected_passes",
			rule: projectedRule,
			files: invariantstest.With(base, map[string]string{
				"lycaon/internal/caller/other.go": `package caller
type Local struct { ModelProjected bool }
func Ok() Local {
	l := Local{ModelProjected: true}
	l.ModelProjected = true
	return l
}
`,
			}),
			want: invariantstest.Passes,
		},
		{
			name: "model_projected_renamed_anchor_fails_closed",
			rule: projectedRule,
			files: invariantstest.With(base, map[string]string{
				"lycaon/internal/llm/transcript/content_provenance.go": `package transcript
import "github.com/lycaon/lycaon/pkg/api"
func ProjectRenamed(msgs []api.Message) []api.Message { return msgs }
`,
			}),
			want: invariantstest.MissesAnchor,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			invariantstest.Expect(t, invariants.Evaluate(invariantstest.Fixture(t, tc.files), tc.rule), tc.want, tc.wantCount)
		})
	}
}
