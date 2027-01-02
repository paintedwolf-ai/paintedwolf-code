package briefinghost

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/briefing"
	"github.com/lycaon/lycaon/internal/briefingstore"
	"github.com/lycaon/lycaon/internal/events"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	wire "github.com/lycaon/lycaon/pkg/api"
)

// gatedText answers once released, so a test can read the pending state.
type gatedText struct{ release chan struct{} }

func (g gatedText) Generate(ctx context.Context, _ briefing.Invocation) (string, string, string, error) {
	select {
	case <-g.release:
		return "Rebuilt from a clean folder.", "provider", "model", nil
	case <-ctx.Done():
		return "", "", "", ctx.Err()
	}
}

type activityProfile struct{}

func (activityProfile) ID() string              { return "tool_activity" }
func (activityProfile) Version() string         { return "1" }
func (activityProfile) Policy() briefing.Policy { return briefing.QueuedPolicy }
func (activityProfile) Resolve(context.Context, briefing.Target) (briefing.Request, error) {
	return briefing.Request{}, nil
}

func request(projectID string) briefing.Request {
	manifest := briefing.Manifest{ProfileID: "tool_activity", ProfileVersion: "1", SectionID: "change", Template: briefing.Template{ID: "change", Version: "1"}, Contract: briefing.OneSentence,
		Items: []briefing.Item{{Key: "receipt", Role: briefing.RoleObservation, SourceKind: "receipt", TextForm: wire.BriefingTextFormLiteral, Inclusion: briefing.IncludedWhole, Text: "go build failed"}}}
	section := briefing.SectionPlan{ID: "change", Mode: briefing.Generated, Manifest: manifest, Prompt: briefing.Prompt{System: "s", User: "u", MaxTokens: 40}}
	return briefing.Request{ProjectID: projectID, ProfileID: "tool_activity", Version: "1", TargetKey: "card", TargetKind: "activity", Policy: briefing.QueuedPolicy, Sections: []briefing.SectionPlan{section}}
}

func TestHostPublishesSnapshotsAndResetsOnPurge(t *testing.T) {
	database := testdbfixture.Open(t, "briefing-host.db")
	project := testdbseed.DefaultProjectID
	otherProject := uuid.NewString()
	testdbseed.InsertProjectRoot(t, database, project, t.TempDir())
	generator := gatedText{release: make(chan struct{})}
	host := New(context.Background(), database, t.TempDir(), generator)
	t.Cleanup(func() { _ = host.Close(context.Background()) })
	testutil.FailErr(t, "register", host.Registry.Register(activityProfile{}))

	hub := events.NewMemoryHub()
	streamA, unsubA, err := hub.Subscribe(t.Context(), events.Subscription{Project: project, Viewer: testutil.HostOwner()})
	testutil.FailErr(t, "subscribe project A", err)
	defer unsubA()
	streamB, unsubB, err := hub.Subscribe(t.Context(), events.Subscription{Project: otherProject, Viewer: testutil.HostOwner()})
	testutil.FailErr(t, "subscribe project B", err)
	defer unsubB()

	host.Publish(hub, nil)

	_, err = host.Engine.Request(t.Context(), request(project))
	testutil.FailErr(t, "request", err)
	pending, err := host.Store.Snapshot(t.Context(), snapshotQuery(project))
	testutil.FailErr(t, "pending snapshot", err)
	if pending.Status != "pending" || len(pending.PendingSections) != 1 || pending.PendingSections[0] != "change" || pending.ReconcileAfterAt == "" {
		t.Fatalf("pending snapshot %+v", pending)
	}
	close(generator.release)
	host.Scheduler.Wait(t.Context())

	snapEnv := testutil.Receive(t, "project A snapshot event", streamA)
	if snapEnv.Topic != wire.EventTopicBriefing || snapEnv.Scope.ProjectID != project {
		t.Fatalf("snapshot envelope = topic:%q scope:%+v, want briefing for %s", snapEnv.Topic, snapEnv.Scope, project)
	}
	var snapEvent wire.BriefingEvent
	testutil.FailErr(t, "decode snapshot event", json.Unmarshal(snapEnv.Data, &snapEvent))
	if snapEvent.Kind != "snapshot" || snapEvent.Snapshot == nil || snapEvent.Snapshot.Result == nil || snapEvent.Snapshot.Result.Summary[0].Text != "Rebuilt from a clean folder." {
		t.Fatalf("published snapshot %+v", snapEvent)
	}
	select {
	case leaked := <-streamB:
		t.Fatalf("unrelated project B received snapshot event: %+v", leaked)
	default:
	}

	testutil.FailErr(t, "purge", host.Purge(t.Context(), hub))
	resetEnv := testutil.Receive(t, "project A reset event", streamA)
	if resetEnv.Topic != wire.EventTopicBriefing || resetEnv.Scope.ProjectID != project {
		t.Fatalf("reset envelope = topic:%q scope:%+v, want briefing for %s", resetEnv.Topic, resetEnv.Scope, project)
	}
	var resetEvent wire.BriefingEvent
	testutil.FailErr(t, "decode reset event", json.Unmarshal(resetEnv.Data, &resetEvent))
	if resetEvent.Kind != "reset" || resetEvent.CacheEpoch != "2" || len(resetEvent.ProfileIds) != 1 || resetEvent.ProfileIds[0] != "tool_activity" {
		t.Fatalf("published reset %+v", resetEvent)
	}
	select {
	case leaked := <-streamB:
		t.Fatalf("unrelated project B received reset event: %+v", leaked)
	default:
	}

	snapshot, err := host.Store.Snapshot(t.Context(), snapshotQuery(project))
	testutil.FailErr(t, "snapshot after purge", err)
	if snapshot.Status != "absent" || snapshot.CacheEpoch != "2" {
		t.Fatalf("purged target survived: %+v", snapshot)
	}
}

func snapshotQuery(project string) briefingstore.SnapshotQuery {
	return briefingstore.SnapshotQuery{ProjectID: project, ProfileID: "tool_activity", Version: "1", Policy: briefing.QueuedPolicy, TargetKey: "card"}
}
