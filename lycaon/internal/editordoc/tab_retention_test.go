package editordoc

import (
	"errors"
	"slices"
	"testing"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/people"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestSuspendedTabProtectsRootWithoutPresence(t *testing.T) {
	f := newExternalFixture(t, map[string]string{"a.txt": "base"})
	d := f.open(t, "a.txt")
	testutil.FailErr(t, "retain tab", f.service.ReplaceRetention(t.Context(), f.project.ID, "window:main", []string{d.ID}, nil, nil))
	f.service.ForgetRemoved([]string{d.ID})
	dependents, err := f.service.LifecycleDependents(t.Context(), f.project.ID, f.rootID)
	testutil.FailErr(t, "read root dependents", err)
	if len(dependents) != 1 || dependents[0].ID != d.ID || dependents[0].Draft != "" {
		t.Fatalf("suspended dependents = %+v", dependents)
	}
	testutil.FailErr(t, "close tab", f.service.ReplaceRetention(t.Context(), f.project.ID, "window:main", nil, nil, nil))
	dependents, err = f.service.LifecycleDependents(t.Context(), f.project.ID, f.rootID)
	testutil.FailErr(t, "read closed dependents", err)
	if len(dependents) != 0 {
		t.Fatalf("closed dependents = %+v", dependents)
	}
}

func TestRetentionReconcilesOrphanWindowsAndPreservesOtherPeople(t *testing.T) {
	f := newExternalFixture(t, map[string]string{"a.txt": "base"})
	d := f.open(t, "a.txt")
	owner, err := f.store.people.HostOwner(t.Context())
	testutil.FailErr(t, "read host owner", err)
	_, err = f.store.db.ExecContext(t.Context(), `DROP INDEX idx_people_one_owner`)
	testutil.FailErr(t, "allow second person in fixture", err)
	otherPersonID := uuid.NewString()
	_, err = f.store.db.ExecContext(t.Context(), `INSERT INTO people (id, role, created_at) VALUES (?, 'owner', '2026-01-01T00:00:00Z')`, otherPersonID)
	testutil.FailErr(t, "seed second person", err)
	otherCtx := people.WithCaller(t.Context(), people.Person{ID: otherPersonID, Role: api.PersonRoleOwner})

	type retentionTuple struct{ personID, clientID string }
	readRetained := func() []retentionTuple {
		t.Helper()
		rows, err := f.store.db.QueryContext(t.Context(),
			`SELECT person_id, client_id FROM editor_document_retention WHERE document_id=? ORDER BY person_id, client_id`, d.ID)
		testutil.FailErr(t, "list retained tuples", err)
		defer func() { _ = rows.Close() }()
		var got []retentionTuple
		for rows.Next() {
			var item retentionTuple
			testutil.FailErr(t, "scan retained tuple", rows.Scan(&item.personID, &item.clientID))
			got = append(got, item)
		}
		testutil.FailErr(t, "iterate retained tuples", rows.Err())
		return got
	}
	assertRetained := func(step string, want []retentionTuple) {
		t.Helper()
		slices.SortFunc(want, func(a, b retentionTuple) int {
			if a.personID != b.personID {
				if a.personID < b.personID {
					return -1
				}
				return 1
			}
			if a.clientID < b.clientID {
				return -1
			}
			if a.clientID > b.clientID {
				return 1
			}
			return 0
		})
		if got := readRetained(); !slices.Equal(got, want) {
			t.Fatalf("%s: retained tuples = %+v, want %+v", step, got, want)
		}
	}

	testutil.FailErr(t, "retain owner lost window", f.service.ReplaceRetention(t.Context(), f.project.ID, "window:lost", []string{d.ID}, nil, nil))
	testutil.FailErr(t, "retain owner restored window", f.service.ReplaceRetention(t.Context(), f.project.ID, "window:restored", []string{d.ID}, nil, nil))
	testutil.FailErr(t, "retain other person window a", f.service.ReplaceRetention(otherCtx, f.project.ID, "window:other-a", []string{d.ID}, nil, nil))
	testutil.FailErr(t, "retain other person window b", f.service.ReplaceRetention(otherCtx, f.project.ID, "window:other-b", []string{d.ID}, nil, nil))

	// Owner's sweep removes only owner's omitted window:lost, preserving window:restored and all of otherPersonID's windows.
	testutil.FailErr(t, "reconcile owner windows", f.service.ReplaceRetention(t.Context(), f.project.ID, "window:main", nil, []string{"window:main", "window:restored"}, nil))
	assertRetained("after owner sweep", []retentionTuple{
		{personID: owner.ID, clientID: "window:restored"},
		{personID: otherPersonID, clientID: "window:other-a"},
		{personID: otherPersonID, clientID: "window:other-b"},
	})

	// Another person cannot release owner's client.
	if err := f.service.ReplaceRetention(otherCtx, f.project.ID, "window:restored", nil, nil, nil); !errors.Is(err, ErrReplicaIdentity) {
		t.Fatalf("foreign release = %v, want ErrReplicaIdentity", err)
	}

	// Other person releasing one of their own clients leaves owner and their remaining client intact.
	testutil.FailErr(t, "release other person window a", f.service.ReplaceRetention(otherCtx, f.project.ID, "window:other-a", nil, nil, nil))
	assertRetained("after other person release", []retentionTuple{
		{personID: owner.ID, clientID: "window:restored"},
		{personID: otherPersonID, clientID: "window:other-b"},
	})

	// Other person's namespace sweep removes only their omitted window:other-b, leaving owner's window:restored intact.
	testutil.FailErr(t, "reconcile other person windows", f.service.ReplaceRetention(otherCtx, f.project.ID, "window:other-main", nil, []string{"window:other-main"}, nil))
	assertRetained("after other person sweep", []retentionTuple{
		{personID: owner.ID, clientID: "window:restored"},
	})
}

func TestStatusesDoNotAdmitDocumentsOrReconcileDisk(t *testing.T) {
	f := newExternalFixture(t, map[string]string{"a.txt": "base"})
	d := f.open(t, "a.txt")
	f.service.replicas.mu.Lock()
	f.service.replicas.evict(t.Context(), d.ID)
	f.service.replicas.mu.Unlock()
	f.write(t, "a.txt", "external")
	missing := uuid.NewString()
	result, err := f.service.Statuses(t.Context(), f.project.ID, []string{d.ID, missing})
	testutil.FailErr(t, "read metadata", err)
	if len(result.Documents) != 1 || result.Documents[0].Revision != d.Revision || len(result.Missing) != 1 || result.Missing[0] != missing {
		t.Fatalf("metadata = %+v", result)
	}
	f.service.replicas.mu.Lock()
	defer f.service.replicas.mu.Unlock()
	if len(f.service.replicas.entries) != 0 {
		t.Fatal("metadata read admitted a replica")
	}
}

func TestStaleInventoryKeepsMarksOfClientsWithLiveStreams(t *testing.T) {
	f := newExternalFixture(t, map[string]string{"a.txt": "base"})
	d := f.open(t, "a.txt")
	testutil.FailErr(t, "retain peer tab", f.service.ReplaceRetention(t.Context(), f.project.ID, "window:peer", []string{d.ID}, nil, nil))
	testutil.FailErr(t, "retain crashed tab", f.service.ReplaceRetention(t.Context(), f.project.ID, "window:crashed", []string{d.ID}, nil, nil))
	live := func(clientID string) bool { return clientID == "window:peer" }
	testutil.FailErr(t, "publish stale inventory", f.service.ReplaceRetention(t.Context(), f.project.ID, "window:main", nil, []string{"window:main"}, live))
	rows, err := f.store.db.QueryContext(t.Context(), `SELECT client_id FROM editor_document_retention WHERE document_id=? ORDER BY client_id`, d.ID)
	testutil.FailErr(t, "list retained clients", err)
	defer func() { _ = rows.Close() }()
	var clients []string
	for rows.Next() {
		var client string
		testutil.FailErr(t, "scan retained client", rows.Scan(&client))
		clients = append(clients, client)
	}
	testutil.FailErr(t, "iterate retained clients", rows.Err())
	if len(clients) != 1 || clients[0] != "window:peer" {
		t.Fatalf("retained clients after stale inventory = %v", clients)
	}
}

func TestRetentionInventoryCannotEraseOtherRuntimeOrItsOwnLiveReference(t *testing.T) {
	f := newExternalFixture(t, map[string]string{"a.txt": "base"})
	d := f.open(t, "a.txt")
	for _, client := range []string{"window:main", "browser:closed", "browser:live"} {
		testutil.FailErr(t, "retain runtime tab", f.service.ReplaceRetention(t.Context(), f.project.ID, client, []string{d.ID}, nil, nil))
	}
	if err := f.service.ReplaceRetention(t.Context(), f.project.ID, "window:main", nil, []string{}, nil); !errors.Is(err, ErrReplicaIdentity) {
		t.Fatalf("empty inventory accepted: %v", err)
	}
	testutil.FailErr(t, "sweep browser orphan", f.service.ReplaceRetention(t.Context(), f.project.ID, "browser:live", []string{d.ID}, []string{"browser:live"}, nil))
	var count int
	testutil.FailErr(t, "count retained runtimes", f.store.db.QueryRowContext(t.Context(), `SELECT count(*) FROM editor_document_retention WHERE document_id=?`, d.ID).Scan(&count))
	if count != 2 {
		t.Fatalf("cross-runtime reference count = %d", count)
	}
}
