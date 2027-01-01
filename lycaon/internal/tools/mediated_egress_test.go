package tools

import (
	"context"
	"testing"

	"github.com/lycaon/lycaon/internal/authzledger"
	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/socketref"
)

type mediatedRecorder struct {
	records []authzledger.MediatedEndpointRecord
	applied []authzledger.CapabilityRecord
}

func (*mediatedRecorder) AppendToolDenied(context.Context, authzledger.ToolDeniedRecord) {}
func (r *mediatedRecorder) AppendCapabilityRecord(_ context.Context, record authzledger.CapabilityRecord) error {
	r.applied = append(r.applied, record)
	return nil
}
func (*mediatedRecorder) AppendDirectIPLifecycle(context.Context, authzledger.DirectIPLifecycleRecord) {
}
func (r *mediatedRecorder) AppendMediatedEndpoint(_ context.Context, rec authzledger.MediatedEndpointRecord) {
	r.records = append(r.records, rec)
}

func TestRecordMediatedEgressKeepsOriginatingTool(t *testing.T) {
	recorder := &mediatedRecorder{}
	RecordMediatedEgress(context.Background(), ToolContext{
		Identity: InvocationIdentity{SessionID: "session"},
		Local:    InvocationLocal{AuthzRecorder: recorder},
	}, "command", []confine.EgressHost{{Host: "example.test", Port: 443, Transport: "tcp", Allowed: true, Attempts: 2}})
	if len(recorder.records) != 1 {
		t.Fatalf("records = %d, want one", len(recorder.records))
	}
	record := recorder.records[0]
	if record.Tool != "command" || len(record.Endpoints) != 1 || record.Endpoints[0].Host != "example.test" {
		t.Fatalf("mediated record = %+v", record)
	}
}

func TestSocketLedgerUsesOnlyMatchingBindings(t *testing.T) {
	recorder := &mediatedRecorder{}
	var grants []confine.SocketGrant
	for _, id := range []string{"first", "second", "third"} {
		grants = append(grants, confine.SocketGrant{ApprovedPath: "alias", ResolvedPath: "destination", Binding: socketref.Binding{ID: id, Enforcement: socketref.RetainedObject}})
	}
	tc := ToolContext{
		Identity: InvocationIdentity{SessionID: "session"},
		Socket:   InvocationSocket{SocketCapabilityRuntime: &memorySocketRuntime{task: grants[:2]}, DurableSocketGrants: grants[:1], SocketGrants: grants},
		Local:    InvocationLocal{AuthzRecorder: recorder},
	}
	recordSocketCapabilityApplied(t.Context(), tc, grants)
	RecordMediatedEgress(t.Context(), tc, "command", []confine.EgressHost{{Host: "example.test", Port: 443, Transport: "tcp"}})
	if len(recorder.applied) != 1 || len(recorder.records) != 1 {
		t.Fatal("missing application or mediated event")
	}
	for _, observed := range [][]authzledger.CapabilitySocket{recorder.applied[0].Sockets, recorder.records[0].Sockets} {
		if len(observed) != len(grants) {
			t.Fatalf("missing socket records %+v", observed)
		}
		for i, want := range []string{"project", "chat", "current_action"} {
			if observed[i].Scope != want {
				t.Fatalf("socket %d scope %q, want %q", i, observed[i].Scope, want)
			}
		}
	}
}
