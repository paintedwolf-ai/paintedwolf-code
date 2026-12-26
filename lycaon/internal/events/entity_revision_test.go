package events

import (
	"context"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestEntityRevisionReachesTheWire(t *testing.T) {
	ctx := context.Background()
	hub := NewMemoryHub()
	pub := &Publisher{
		Hub:            hub,
		SessionProject: func(context.Context, string) (string, bool) { return "54f6d2ef-89c3-56e9-9a76-f6b1a2a54476", true },
	}

	ch, unsubscribe, err := hub.Subscribe(ctx, Subscription{Project: "54f6d2ef-89c3-56e9-9a76-f6b1a2a54476", Viewer: testutil.HostOwner()})
	testutil.FailErr(t, "hub.Subscribe", err)
	defer unsubscribe()

	cases := []struct {
		name    string
		topic   api.EventTopic
		publish func()
		want    uint64
	}{
		{
			"workflow run transition carries the run revision",
			api.EventTopicWorkflow,
			func() {
				pub.PublishWorkflow(ctx, "54f6d2ef-89c3-56e9-9a76-f6b1a2a54476", "session-1", api.WorkflowEvent{
					Event: "run.updated", WorkflowRunID: "run-1",
					Run: &api.WorkflowRun{ID: "run-1", SessionID: "session-1", Revision: 7},
				})
			},
			7,
		},
		{"progress carries its session revision", api.EventTopicProgress, func() { pub.PublishProgress(ctx, "session-1", 3) }, 3},
		{"queue carries its draft revision", api.EventTopicQueue, func() { pub.PublishQueue(ctx, "session-1", 4) }, 4},
		{"findings carries its session revision", api.EventTopicFindings, func() { pub.PublishFindings(ctx, "session-1", 5) }, 5},
		{
			"continuation notice carries its revision",
			api.EventTopicContinuationNotice,
			func() {
				pub.PublishContinuationNotice(ctx, "54f6d2ef-89c3-56e9-9a76-f6b1a2a54476", api.ContinuationNotice{
					SessionID: "session-1", Revision: 6,
				})
			},
			6,
		},
		{
			"agent presence carries its revision",
			api.EventTopicAgentPresence,
			func() {
				pub.PublishAgentPresence(ctx, api.AgentPresenceEvent{
					ProjectID: "54f6d2ef-89c3-56e9-9a76-f6b1a2a54476", SessionID: "session-1", Revision: 8,
				})
			},
			8,
		},
		{
			"project background carries its revision",
			api.EventTopicProjectBackground,
			func() {
				pub.PublishProjectBackground(ctx, api.ProjectBackgroundEvent{
					ProjectID: "54f6d2ef-89c3-56e9-9a76-f6b1a2a54476", Revision: 9,
				})
			},
			9,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tc.publish()
			hub.FlushDebounced()
			for {
				select {
				case env := <-ch:
					// PublishWorkflow also fans out board and attention refreshes.
					if env.Topic != tc.topic {
						continue
					}
					if env.EntityRevision != tc.want {
						t.Fatalf("%s entity_revision = %d, want %d", env.Topic, env.EntityRevision, tc.want)
					}
					return
				case <-t.Context().Done():
					t.Fatal("timeout waiting for the event under test")
				}
			}
		})
	}
}
