package invariants_test

import (
	"testing"

	"github.com/lycaon/lycaon/test/contract/invariants"
	"github.com/lycaon/lycaon/test/contract/invariants/closure"
	"github.com/lycaon/lycaon/test/contract/invariants/invariantstest"
)

func TestPublishedRevision(t *testing.T) {
	t.Parallel()
	rule := invariantstest.Rule(t, closure.Family, "revisioned-event-topics-never-regress")
	for _, tc := range []struct {
		fields string
		want   invariantstest.Outcome
	}{
		{"EntityRevision: 3", invariantstest.Passes},
		{"", invariantstest.Violates},
	} {
		corpus := invariantstest.Fixture(t, map[string]string{
			"docs/openapi/vocab/EventTopic.yaml": "values: [{id: ping, payload: 'events.yaml#/components/schemas/PingPayload'}]\n",
			"lycaon/pkg/api/topic.go": `package api
type EventTopic string
const Ping EventTopic = "ping"
type PingPayload struct { Revision int64 }
`,
			"lycaon/internal/events/publish.go": `package events
import "github.com/lycaon/lycaon/pkg/api"
type PublishKey struct { EntityRevision int64 }
type Bus struct{}
func (Bus) Publish(api.EventTopic, PublishKey) {}
func send(b Bus) { b.Publish(api.Ping, PublishKey{` + tc.fields + `}) }
`,
		})
		result := invariants.Evaluate(corpus, rule)
		invariantstest.Expect(t, result, tc.want, 0)
		if tc.want == invariantstest.Violates {
			invariantstest.ExpectSite(t, result.Violations, "lycaon/internal/events/publish.go", 6, 20, invariants.ID{Call: "check", Finding: "violation", Key: "ping"})
		}
	}
}

func TestPublishedRevisionOrderingAndDominance(t *testing.T) {
	t.Parallel()
	rule := invariantstest.Rule(t, closure.Family, "revisioned-event-topics-never-regress")
	for _, tc := range []struct {
		name string
		body string
		want invariantstest.Outcome
	}{
		{
			name: "assigned before publish",
			body: `var key PublishKey
	key.EntityRevision = 3
	b.Publish(api.Ping, key)`,
			want: invariantstest.Passes,
		},
		{
			name: "assigned after publish",
			body: `var key PublishKey
	b.Publish(api.Ping, key)
	key.EntityRevision = 3`,
			want: invariantstest.Violates,
		},
		{
			name: "assigned only inside conditional branch",
			body: `var key PublishKey
	if flag {
		key.EntityRevision = 3
	}
	b.Publish(api.Ping, key)`,
			want: invariantstest.Violates,
		},
		{
			name: "reassigned without revision before publish",
			body: `key := PublishKey{EntityRevision: 3}
	key = PublishKey{}
	b.Publish(api.Ping, key)`,
			want: invariantstest.Violates,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			corpus := invariantstest.Fixture(t, map[string]string{
				"docs/openapi/vocab/EventTopic.yaml": "values: [{id: ping, payload: 'events.yaml#/components/schemas/PingPayload'}]\n",
				"lycaon/pkg/api/topic.go": `package api
type EventTopic string
const Ping EventTopic = "ping"
type PingPayload struct { Revision int64 }
`,
				"lycaon/internal/events/publish.go": `package events
import "github.com/lycaon/lycaon/pkg/api"
type PublishKey struct { EntityRevision int64 }
type Bus struct{}
func (Bus) Publish(api.EventTopic, PublishKey) {}
func send(b Bus, flag bool) {
	` + tc.body + `
}
`,
			})
			result := invariants.Evaluate(corpus, rule)
			invariantstest.Expect(t, result, tc.want, 0)
		})
	}
}
