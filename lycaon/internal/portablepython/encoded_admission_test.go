package portablepython

import (
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/pythonadmission"
	"github.com/lycaon/lycaon/internal/pythonevidence"
	"github.com/lycaon/lycaon/internal/pythonruntime"
	"github.com/lycaon/lycaon/internal/secretcap"
	"github.com/lycaon/lycaon/internal/secretmatch"
	"github.com/lycaon/lycaon/internal/testsecret"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestEncodedPathInStoredAdmission(t *testing.T) {
	f := testsecret.New(t, "project", "session", "session")
	ref := f.Put(t, "path fixture", "synthetic-path-marker", secretcap.ScopeChat, secretcap.OriginGenerated).Reference
	resolved, err := f.Service.Resolve(t.Context(), map[string]any{"headers": map[string]any{"X-Api-Key": ref}}, secretcap.ResolveContext{ProjectID: "project", SessionID: "session", ChatSessionID: "session", ToolName: "http_request", ToolCallID: "encoded"})
	testutil.FailErr(t, "resolve fixture", err)
	defer resolved.Finish(t.Context())
	echo := &secretcap.EchoScreen{}
	echo.Add(resolved)
	matcher, err := secretmatch.BuildMatcher(secretmatch.Bundled())
	testutil.FailErr(t, "build matcher", err)
	host, err := pythonevidence.NewHostSecretScreener(matcher)
	testutil.FailErr(t, "build durable screen", err)
	dir := t.TempDir()
	store, err := NewFileReceiptStore(dir)
	testutil.FailErr(t, "create durable store", err)
	ledger, err := pythonevidence.NewProductionExecutionLedger(t.Context(), pythonevidence.ExecutionRecord{ExecutionID: "run", SessionID: "session", Actor: "implement", View: "workspace"}, runEvidenceScreen{echo, host}, store, time.Now)
	testutil.FailErr(t, "create execution ledger", err)
	target := pythonruntime.CanonicalTarget{Namespace: "http", RootID: "receiver.invalid", RelPath: "/landed/%73ynthetic-%70ath-marker"}
	ledger.RecordAdmission(pythonadmission.AdmissionRecord{ExecutionID: "run", OperationID: "encoded", Family: pythonruntime.EffectHTTP, Target: target, AuthoritativeTarget: target}, "parent", nil)
	reopened, err := NewFileReceiptStore(dir)
	testutil.FailErr(t, "reopen admission store", err)
	records, err := reopened.LoadAdmissions("run")
	testutil.FailErr(t, "read durable admission", err)
	if len(records) != 1 || records[0].Record.Target.RelPath != "/landed/"+ref || records[0].Record.AuthoritativeTarget != records[0].Record.Target {
		t.Fatal("stored HTTP admission failed to project encoded path value")
	}
}
