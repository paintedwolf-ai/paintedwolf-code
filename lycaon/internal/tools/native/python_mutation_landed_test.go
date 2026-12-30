package native

import (
	"testing"

	"github.com/lycaon/lycaon/internal/pythondocuments"
	"github.com/lycaon/lycaon/internal/pythonruntime"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestPythonMutationDoorRecoversTheSameRevision(t *testing.T) {
	dir := t.TempDir()
	ledger := &recordingPythonLedger{fakeSourceLedger: &fakeSourceLedger{}}
	tc := provenanceCtx(dir, ledger.fakeSourceLedger)
	tc.Source.SourceLedger = ledger
	roots := []pythondocuments.HostRootConfig{{ID: "project", Dir: dir}}
	req := pythondocuments.PublishWriteRequest{
		Target:       pythonruntime.CanonicalTarget{Namespace: pythonruntime.NamespaceWorkspace, RootID: "project", DocumentID: "notes", RelPath: "notes.txt"},
		BaseRevision: pythondocuments.DocumentRevision{RootID: "project", DocumentID: "notes", Absent: true},
		Create:       true,
		Bytes:        []byte("notes"),
	}
	saved, err := NewPythonMutationDoor(tc, roots).ApplyFile(t.Context(), req)
	testutil.FailErr(t, "save notes", err)
	reopened := NewPythonMutationDoor(tc, roots)
	recovered, ok := reopened.WriteLanded(req)
	rev := recovered.CommittedRevision
	if !ok || rev != saved.CommittedRevision || rev.DocumentID != req.Target.DocumentID || rev.DiskSHA256 != pythondocuments.SHA256Hex(req.Bytes) {
		t.Fatalf("saved %+v, recovered %+v, found %t", saved, recovered, ok)
	}
	removed, err := reopened.RemovePath(t.Context(), pythondocuments.PublishDeleteRequest{Target: req.Target, BaseRevision: rev})
	testutil.FailErr(t, "remove notes", err)
	if _, ok := reopened.WriteLanded(req); ok || removed.CommittedRevision != req.BaseRevision || len(ledger.Records()) != 2 {
		t.Fatalf("removed %+v, still present %t, records %d", removed, ok, len(ledger.Records()))
	}
}
