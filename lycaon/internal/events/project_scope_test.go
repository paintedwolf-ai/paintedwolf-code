package events

import (
	"testing"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestProjectScopesUseUUIDs(t *testing.T) {
	for _, topic := range api.AllEventTopicValues() {
		t.Run(string(topic), func(t *testing.T) {
			for _, project := range []string{"invalid", "/tmp/project", "1234", "00000000-0000-0000-0000-00000000000z"} {
				if err := ValidatePublishScope(topic, PublishKey{Project: project, EntityRevision: 1}); err == nil {
					t.Errorf("accepted invalid project scope %q", project)
				}
			}
			if err := ValidatePublishScope(topic, PublishKey{Project: "018eca20-5608-7a55-824f-920998f472b2", EntityRevision: 1}); err != nil {
				t.Fatalf("valid project scope: %v", err)
			}
		})
	}
}

func TestPublishEventIDRequiresUUIDOrEmpty(t *testing.T) {
	const projectID = "018eca20-5608-7a55-824f-920998f472b2"
	const validEventID = "54f6d2ef-89c3-56e9-9a76-f6b1a2a54476"

	for _, bad := range []string{"not-a-uuid", "ev-1", "00000000-0000-0000-0000-00000000000z"} {
		if err := ValidatePublishScope(api.EventTopicProgress, PublishKey{Project: projectID, EventID: bad}); err == nil {
			t.Errorf("ValidatePublishScope accepted non-UUID EventID %q", bad)
		}
		hub := NewMemoryHub()
		if err := hub.Publish(t.Context(), api.EventTopicProgress, PublishKey{Project: projectID, EventID: bad}, api.ProgressEvent{Revision: 1}); err == nil {
			t.Errorf("Publish accepted non-UUID EventID %q", bad)
		}
	}

	if err := ValidatePublishScope(api.EventTopicProgress, PublishKey{Project: projectID, EventID: validEventID}); err != nil {
		t.Fatalf("valid EventID rejected: %v", err)
	}
	if err := ValidatePublishScope(api.EventTopicProgress, PublishKey{Project: projectID}); err != nil {
		t.Fatalf("empty EventID rejected: %v", err)
	}

	hub := NewMemoryHub()
	ch, unsub, err := hub.Subscribe(t.Context(), Subscription{Project: projectID, Viewer: testutil.HostOwner()})
	testutil.FailErr(t, "subscribe", err)
	defer unsub()

	testutil.FailErr(t, "publish with empty EventID",
		hub.Publish(t.Context(), api.EventTopicProgress, PublishKey{Project: projectID}, api.ProgressEvent{Revision: 1}))
	env := testutil.Receive(t, "generated UUID event", ch)
	if err := uuid.Validate(env.EventID); err != nil {
		t.Fatalf("generated EventID %q is not a valid UUID: %v", env.EventID, err)
	}

	testutil.FailErr(t, "publish with explicit UUID EventID",
		hub.Publish(t.Context(), api.EventTopicProgress, PublishKey{Project: projectID, EventID: validEventID}, api.ProgressEvent{Revision: 2}))
	env = testutil.Receive(t, "explicit UUID event", ch)
	if env.EventID != validEventID {
		t.Fatalf("published EventID = %q want %q", env.EventID, validEventID)
	}
}
