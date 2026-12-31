package eventing

import (
	"context"
	"encoding/json"
	"maps"
	"math/rand"
	"reflect"
	"testing"
	"testing/quick"

	"github.com/lycaon/lycaon/internal/eventoutbox"
	"github.com/lycaon/lycaon/internal/events"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

type countingProjectLookup struct {
	calls int
}

func (l *countingProjectLookup) ResolveProject(context.Context, string) (string, string, bool, error) {
	l.calls++
	return "looked-up-project", "", true, nil
}

func TestSourceChangedTxDoesNotReenterProjectLookup(t *testing.T) {
	sqlDB := testdbfixture.Open(t, "store.db")

	lookup := &countingProjectLookup{}
	feed := outboxSourceFeed{outbox: eventoutbox.New(sqlDB, nil), lookup: lookup}
	tx, err := sqlDB.BeginTx(t.Context(), nil)
	testutil.FailErr(t, "begin transaction", err)
	testutil.FailErr(t, "enqueue source change", feed.SourceChangedTx(
		t.Context(),
		tx,
		api.SourceChangesEvent{
			ProjectID: " 54f6d2ef-89c3-56e9-9a76-f6b1a2a54476 ", WorkspaceID: "workspace-1",
			WorkspaceKind: api.SourceWorkspaceKindProject,
			Changes:       []api.SourceChange{{RootID: "root-1", Path: "src/main.go"}},
		},
	))
	testutil.FailErr(t, "commit transaction", tx.Commit())

	if lookup.calls != 0 {
		t.Fatalf("project lookup calls = %d, want 0 inside transaction", lookup.calls)
	}
	var projectID, sessionID, facet string
	err = sqlDB.QueryRowContext(t.Context(), `
		SELECT project_id, session_id, facet
		FROM event_outbox
	`).Scan(&projectID, &sessionID, &facet)
	testutil.FailErr(t, "read queued event", err)
	if projectID != "54f6d2ef-89c3-56e9-9a76-f6b1a2a54476" || sessionID != "" || facet != "project\x00workspace-1\x00root-1\x00src/main.go" {
		t.Fatalf("queued scope = (%q, %q, %q)", projectID, sessionID, facet)
	}
}

func TestSourceChangeFacetsSeparateWorkspaceKinds(t *testing.T) {
	event := api.SourceChangesEvent{
		WorkspaceID: "workspace-1",
		Changes:     []api.SourceChange{{RootID: "root-1", Path: "src/main.go"}},
	}
	event.WorkspaceKind = api.SourceWorkspaceKindProject
	projectFacet := sourceChangesFacet(event)
	event.WorkspaceKind = api.SourceWorkspaceKindWorker
	if workerFacet := sourceChangesFacet(event); workerFacet == projectFacet {
		t.Fatalf("workspace facets collided: %q", workerFacet)
	}
}

// The hub keeps only the latest pending event per facet. Whatever two source
// events share one window, a subscriber must still learn every fact in both.
func TestCoalescedSourceEventsKeepEveryFact(t *testing.T) {
	var sent []api.SourceChangesEvent
	for _, resync := range []bool{false, true} {
		for _, gitChanged := range []bool{false, true} {
			for _, changes := range [][]api.SourceChange{
				{},
				{{RootID: "root-1", Path: "a.go", Op: api.SourceChangeOpWrite}},
				{{RootID: "root-1", Path: "a.go", FromPath: "b.go", Op: api.SourceChangeOpRename}},
				{{RootID: "root-1", Path: "a.go", FromRootID: "root-2", FromPath: "b.go", Op: api.SourceChangeOpRename}},
				{{RootID: "root-1", Path: "a.go", Op: api.SourceChangeOpWrite}, {RootID: "root-1", Path: "c.go", Op: api.SourceChangeOpWrite}},
				{{RootID: "root-1", Path: "a.go", FromPath: "b.go", Op: api.SourceChangeOpRename}, {RootID: "root-1", Path: "c.go", Op: api.SourceChangeOpWrite}},
			} {
				sent = append(sent, api.SourceChangesEvent{
					ProjectID: testdbseed.DefaultProjectID, WorkspaceID: "workspace-1", WorkspaceKind: api.SourceWorkspaceKindProject,
					Changes: changes, Resync: resync, GitChanged: gitChanged,
				})
			}
		}
	}
	type fact struct{ kind, root, path string }
	learn := func(facts map[fact]bool, ev api.SourceChangesEvent) {
		if ev.Resync {
			facts[fact{kind: "resync"}] = true
		}
		if ev.GitChanged {
			facts[fact{kind: "git"}] = true
		}
		for _, change := range ev.Changes {
			facts[fact{"changed", change.RootID, change.Path}] = true
			if change.FromPath != "" {
				facts[fact{"left", change.FromRootID, change.FromPath}] = true
			}
		}
	}
	for _, first := range sent {
		for _, second := range sent {
			hub := events.NewMemoryHub()
			delivered, unsubscribe, err := hub.Subscribe(t.Context(), events.Subscription{Viewer: testutil.HostOwner()})
			testutil.FailErr(t, "subscribe", err)
			want, got := map[fact]bool{}, map[fact]bool{}
			for _, ev := range []api.SourceChangesEvent{first, second} {
				learn(want, ev)
				key := events.PublishKey{Project: ev.ProjectID, Facet: sourceChangesFacet(ev)}
				testutil.FailErr(t, "publish", hub.Publish(t.Context(), api.EventTopicSourceChanged, key, ev))
			}
			hub.FlushDebounced()
			unsubscribe()
			for envelope := range delivered {
				var ev api.SourceChangesEvent
				testutil.FailErr(t, "decode", json.Unmarshal(envelope.Data, &ev))
				learn(got, ev)
			}
			if !maps.Equal(got, want) {
				t.Errorf("sent %+v then %+v: subscriber learned %v, want %v", first, second, got, want)
			}
		}
	}
}

// Every field of a source event either tells two events apart in the merge key
// or is declared here as one whose latest value replaces the earlier ones.
func TestEverySourceEventFieldSurvivesAMerge(t *testing.T) {
	latestWins := map[string]bool{
		"Op": true, "Origin": true, "IsDir": true, "SessionID": true, "WorkerID": true,
		"Turn": true, "ToolCallID": true, "AfterSHA256": true, "ChangedAt": true,
	}
	event := func() *api.SourceChangesEvent {
		return &api.SourceChangesEvent{
			ProjectID: "project", WorkspaceID: "workspace", WorkspaceKind: api.SourceWorkspaceKindProject,
			Changes: []api.SourceChange{{RootID: "root", Path: "to.go", FromRootID: "from", FromPath: "from.go"}},
		}
	}
	mergeKey := func(ev *api.SourceChangesEvent) events.PublishKey {
		return events.PublishKey{Project: ev.ProjectID, Facet: sourceChangesFacet(*ev)}
	}
	random := rand.New(rand.NewSource(1))
	for _, part := range []func(*api.SourceChangesEvent) reflect.Value{
		func(ev *api.SourceChangesEvent) reflect.Value { return reflect.ValueOf(ev).Elem() },
		func(ev *api.SourceChangesEvent) reflect.Value { return reflect.ValueOf(&ev.Changes[0]).Elem() },
	} {
		fields := part(event()).Type()
		for i := range fields.NumField() {
			field := fields.Field(i)
			if field.Type == reflect.TypeFor[[]api.SourceChange]() {
				continue // The second part goes through the fields of a change.
			}
			if latestWins[field.Name] {
				delete(latestWins, field.Name)
				continue
			}
			changed := event()
			value := part(changed).Field(i)
			for before := value.Interface(); reflect.DeepEqual(value.Interface(), before); {
				other, ok := quick.Value(field.Type, random)
				if !ok {
					t.Fatalf("no other value for %s.%s", fields.Name(), field.Name)
				}
				value.Set(other)
			}
			if mergeKey(changed) == mergeKey(event()) {
				t.Errorf("%s.%s is lost when a later event replaces an earlier one", fields.Name(), field.Name)
			}
		}
	}
	if len(latestWins) != 0 {
		t.Errorf("a source event has no fields %v", latestWins)
	}
}

func TestWorkerPresenceResolvesParentChatAndKeepsWorkerTaskIdentity(t *testing.T) {
	database := testdbfixture.Open(t, "presence-placement.db")
	testdbseed.InsertSessionWithRoot(t, database, "parent", testdbseed.DefaultProjectID, t.TempDir())
	sessions := store.NewSQL(database)
	parent, err := sessions.Sessions.Get(t.Context(), "parent")
	testutil.FailErr(t, "read parent chat", err)
	child, err := sessions.Sessions.CreateChild(t.Context(), parent, api.SpawnChildRequest{AgentType: "implementer"})
	testutil.FailErr(t, "create worker session", err)
	job := "task"
	var fault error
	chats := presenceChats{store: sessions.Sessions, workerJobs: func(_ context.Context, id string) (*api.WorkerTask, bool, error) {
		if id != child.ID {
			t.Fatalf("task lookup changed session:%q", id)
		}
		return &api.WorkerTask{ID: job}, job != "", fault
	}}
	first, ok := chats.Chat(t.Context(), " "+child.ID+" ")
	if !ok || first.SessionID != parent.ID || first.JobID != "task" || first.ProjectID != parent.ProjectID {
		t.Fatalf("worker placement=%+v,%v", first, ok)
	}
	fault = context.Canceled
	if _, ok := chats.Chat(t.Context(), child.ID); ok {
		t.Fatal("failed job lookup reused a stale job")
	}
	fault, job = nil, ""
	if _, ok := chats.Chat(t.Context(), child.ID); ok {
		t.Fatal("unbound child acquired a job")
	}
	job = "next"
	cached, ok := chats.Chat(t.Context(), child.ID)
	if !ok || cached.SessionID != first.SessionID || cached.JobID != job || cached.Title != "" {
		t.Fatalf("cached placement changed durable identity:%+v", cached)
	}
	if _, ok := chats.Chat(t.Context(), "missing"); ok {
		t.Fatal("missing chat acquired a presence placement")
	}
}

func TestBatchedRenamesPreserveDistinctSourceRootsThroughOutbox(t *testing.T) {
	for _, transactional := range []bool{false, true} {
		name := "ordinary"
		if transactional {
			name = "transactional"
		}
		t.Run(name, func(t *testing.T) {
			sqlDB := testdbfixture.Open(t, "store.db")
			hub := events.NewMemoryHub()
			delivered, unsubscribe, err := hub.Subscribe(t.Context(), events.Subscription{Viewer: testutil.HostOwner()})
			testutil.FailErr(t, "subscribe", err)

			outbox := eventoutbox.New(sqlDB, hub)
			feed := outboxSourceFeed{outbox: outbox}

			evRoot2 := api.SourceChangesEvent{
				ProjectID:     testdbseed.DefaultProjectID,
				WorkspaceID:   "ws-1",
				WorkspaceKind: api.SourceWorkspaceKindProject,
				Changes: []api.SourceChange{
					{RootID: "root-1", Path: "a.go", FromRootID: "root-2", FromPath: "b.go", Op: api.SourceChangeOpRename},
					{RootID: "root-1", Path: "c.go", Op: api.SourceChangeOpWrite, AfterSHA256: "sha-1"},
				},
			}
			evRoot3 := api.SourceChangesEvent{
				ProjectID:     testdbseed.DefaultProjectID,
				WorkspaceID:   "ws-1",
				WorkspaceKind: api.SourceWorkspaceKindProject,
				Changes: []api.SourceChange{
					{RootID: "root-1", Path: "a.go", FromRootID: "root-3", FromPath: "b.go", Op: api.SourceChangeOpRename},
					{RootID: "root-1", Path: "c.go", Op: api.SourceChangeOpWrite, AfterSHA256: "sha-2"},
				},
			}
			evRoot3Updated := evRoot3
			evRoot3Updated.Changes = []api.SourceChange{
				{RootID: "root-1", Path: "a.go", FromRootID: "root-3", FromPath: "b.go", Op: api.SourceChangeOpRename},
				{RootID: "root-1", Path: "c.go", Op: api.SourceChangeOpWrite, AfterSHA256: "sha-latest"},
			}

			enqueue := func(ev api.SourceChangesEvent) {
				t.Helper()
				if !transactional {
					testutil.FailErr(t, "SourceChanged", feed.SourceChanged(t.Context(), ev))
					return
				}
				tx, txErr := sqlDB.BeginTx(t.Context(), nil)
				testutil.FailErr(t, "begin tx", txErr)
				testutil.FailErr(t, "SourceChangedTx", feed.SourceChangedTx(t.Context(), tx, ev))
				testutil.FailErr(t, "commit tx", tx.Commit())
			}

			enqueue(evRoot2)
			enqueue(evRoot3)
			enqueue(evRoot3Updated)

			outbox.Start(t.Context())
			testutil.FailErr(t, "outbox.Wait", outbox.Wait(t.Context()))
			testutil.FailErr(t, "outbox.Close", outbox.Close())
			hub.FlushDebounced()
			unsubscribe()

			departures := map[string]bool{}
			latestSHA := ""
			for env := range delivered {
				var ev api.SourceChangesEvent
				testutil.FailErr(t, "decode", json.Unmarshal(env.Data, &ev))
				for _, ch := range ev.Changes {
					if ch.FromPath != "" {
						departures[ch.FromRootID+":"+ch.FromPath] = true
					}
					if ch.Path == "c.go" && ch.AfterSHA256 != "" {
						latestSHA = ch.AfterSHA256
					}
				}
			}
			if !departures["root-2:b.go"] || !departures["root-3:b.go"] {
				t.Fatalf("coalesced batched renames lost departure: got %v, want both root-2:b.go and root-3:b.go", departures)
			}
			if latestSHA != "sha-latest" {
				t.Fatalf("latest same-path update SHA = %q, want sha-latest", latestSHA)
			}
		})
	}
}
