package toolhost

import (
	"context"
	"database/sql"
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/lycaon/lycaon/internal/credentialstore"
	"github.com/lycaon/lycaon/internal/credentialstore/credentialstoretest"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/hostcmd"
	"github.com/lycaon/lycaon/internal/portablepython"
	"github.com/lycaon/lycaon/internal/programtest"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/pythondocuments"
	"github.com/lycaon/lycaon/internal/pythonruntime"
	"github.com/lycaon/lycaon/internal/scratchexport"
	"github.com/lycaon/lycaon/internal/secretcap"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native/command"
)

type bindingReadCounter struct {
	db.Handle
	reads atomic.Int64
}

func (c *bindingReadCounter) QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	if strings.HasPrefix(query, "-- name: ListVisibleManagedSecrets ") {
		c.reads.Add(1)
	}
	return c.Handle.QueryContext(ctx, query, args...)
}

type bindingValueCounter struct {
	*credentialstore.Store
	reads atomic.Int64
}

func (c *bindingValueCounter) Get(id string) (credentialstore.SecretValue, bool) {
	c.reads.Add(1)
	return c.Store.Get(id)
}

func TestPythonBindingReadsPerCall(t *testing.T) {
	image, err := portablepython.DiscoverImageDir()
	if err != nil && os.Getenv("PW_REQUIRE_NATIVE_QUAL") != "1" && os.Getenv(portablepython.EnvImageDir) == "" {
		t.Skip("staged portable Python image unavailable")
	}
	testutil.FailErr(t, "discover Python runtime", err)
	svc, err := portablepython.NewService(t.Context(), portablepython.ServiceConfig{ImageDir: image, ScratchRoot: t.TempDir()})
	testutil.FailErr(t, "create Python service", err)
	t.Cleanup(func() { testutil.FailErr(t, "close Python service", svc.Close(t.Context())) })

	f := programtest.New(t, programtest.Options{})
	runner := &portablePythonRunner{boundary: f.Boundary}
	services := CommandServices{pythonRunner: runner, commandTool: &command.CommandTool{Runner: hostcmd.NewRunner(), Boundary: f.Boundary, Programs: f.Runtime}}
	services.SetPortablePython(svc)
	services.setProgramExecutor(f.Runtime.Executor)
	counter := &bindingReadCounter{Handle: f.Database}
	values := &bindingValueCounter{Store: credentialstoretest.Open(t, credentialstore.Slot{
		Path: filepath.Join(t.TempDir(), credentialstore.VaultBasename), Namespace: credentialstore.NamespaceManagedSecrets, Context: "binding count",
	}, func(string) bool { return true })}
	store := secretcap.NewWithStore(counter, values, nil)
	f.Runtime.Executor.Secrets.SetSecretResolver(store)
	f.Runtime.PortablePython = runner

	for _, code := range []string{"print('ready')", "import os; list(os.environ); list(os.environ); os.getenv('MISSING'); print('ready')"} {
		before, valueBefore := counter.reads.Load(), values.reads.Load()
		raw, err := f.Invoke(t, t.Context(), "python", map[string]any{"code": code}, runner.Run)
		testutil.FailErr(t, "run Python for binding count", err)
		var out portablepython.ToolResponse
		testutil.FailErr(t, "decode Python result", json.Unmarshal([]byte(raw), &out))
		reads := counter.reads.Load() - before
		valueReads := values.reads.Load() - valueBefore
		t.Logf("direct Python metadata reads=%d value reads=%d", reads, valueReads)
		if reads != 1 || valueReads != 0 || !out.CleanCompletion || out.Stdout != "ready\n" {
			t.Fatalf("binding metadata reads %d, completed %t", reads, out.CleanCompletion)
		}
	}
	meta, err := store.Generate(t.Context(), secretcap.GenerateRequest{ProjectID: testdbseed.DefaultProjectID, SessionID: f.Session,
		OperationID: "binding-count", Name: "service token", Variable: "SERVICE_TOKEN", Scope: secretcap.ScopeProject, Purpose: "count guest binding access"})
	testutil.FailErr(t, "generate binding for program", err)
	ids := values.IDs()
	if len(ids) != 1 {
		t.Fatal("expected a single stored value version")
	}
	before := values.reads.Load()
	if _, ok := values.Get(ids[0]); !ok || values.reads.Load()-before != 1 {
		t.Fatal("value read control failed")
	}

	testutil.FailErr(t, "register native command", f.Runtime.Registry.Register("command", services.commandTool.Run))
	for _, step := range []string{"first", "second"} {
		probe := "import os\ndef test_environment():\n    assert os.environ['SERVICE_TOKEN'] == " + strconv.Quote(meta.Reference) + "\n    print('observed-" + step + "')\n"
		testutil.FailErr(t, "write program probe", os.WriteFile(filepath.Join(f.Dir, "test_"+step+".py"), []byte(probe), 0o600))
	}

	metadataBefore, valueBefore := counter.reads.Load(), values.reads.Load()
	raw, err := f.Invoke(t, t.Context(), "command", map[string]any{"command": "pytest -s -q test_first.py && pytest -s -q test_second.py"}, func(ctx context.Context, args map[string]any, tc tools.ToolContext) (string, error) {
		return f.Runtime.Executor.Invoke(ctx, "command", args, tc)
	})
	testutil.FailErr(t, "invoke multi-step command", err)
	var result command.ProgramOutcome
	testutil.FailErr(t, "decode multi-step result", json.Unmarshal([]byte(raw), &result))
	metadataReads, valueReads := counter.reads.Load()-metadataBefore, values.reads.Load()-valueBefore
	t.Logf("command with two managed pytest steps metadata reads=%d value reads=%d", metadataReads, valueReads)
	if result.State != "completed" || result.Status != 0 || !strings.Contains(result.Stdout, "observed-first") || !strings.Contains(result.Stdout, "observed-second") {
		t.Fatalf("multi-step command state %s status %d stop %s", result.State, result.Status, result.StopCode)
	}
	if metadataReads != 1 || valueReads != 0 {
		t.Fatal("program did not reuse one metadata-only binding snapshot")
	}

}

func TestPythonScratchReadbackPreservesExternalAndMixedCustody(t *testing.T) {
	ctx := t.Context()
	scratchDir := t.TempDir()
	metaDir := t.TempDir()
	svc := scratchexport.NewService(scratchexport.NewSessionQuota(1<<20), nil)

	_, err := svc.Publish(ctx, scratchexport.ServiceRequest{
		SessionID:              "sess-py",
		InvocationID:           "inv-py-ext",
		ScratchRoot:            scratchDir,
		HostMetaRoot:           metaDir,
		Destination:            "ext.txt",
		ConfiguredSpillCeiling: 1024,
		Origin: scratchexport.OriginInput{
			Custody:           scratchexport.CustodyExternal,
			ExternalUntrusted: true,
			SourceTool:        "fetch_url",
			SourceURLs:        []string{"https://untrusted.example.test/py"},
		},
		AuthorizeWrite: func(context.Context, scratchexport.Destination) error { return nil },
		Frame: func(int64) (scratchexport.FramedPayload, error) {
			return scratchexport.FramedPayload{Format: scratchexport.FormatText, Bytes: []byte("python external bytes"), Complete: true}, nil
		},
	})
	testutil.FailErr(t, "publish ext.txt", err)

	_, err = svc.Publish(ctx, scratchexport.ServiceRequest{
		SessionID:              "sess-py",
		InvocationID:           "inv-py-mix",
		ScratchRoot:            scratchDir,
		HostMetaRoot:           metaDir,
		Destination:            "mixed.json",
		ConfiguredSpillCeiling: 1024,
		Origin: scratchexport.OriginInput{
			Custody:           scratchexport.CustodyMixed,
			ExternalUntrusted: true,
			SourceTool:        "recall",
		},
		AuthorizeWrite: func(context.Context, scratchexport.Destination) error { return nil },
		Frame: func(int64) (scratchexport.FramedPayload, error) {
			return scratchexport.FramedPayload{Format: scratchexport.FormatJSON, Bytes: []byte(`{"hits":[]}`), Complete: true}, nil
		},
	})
	testutil.FailErr(t, "publish mixed.json", err)

	// 1. Python HostDocumentStore read of external @scratch/ext.txt emits ContentFlow
	// (for command-hosted Python) AND sets tc.Effects.Out.RetrievedFrom (for direct Python)!
	extOut := &tools.ToolInvocationOut{}
	extTC := tools.ToolContext{
		Identity: tools.InvocationIdentity{SessionID: "sess-py"},
		Host: tools.InvocationHost{
			SessionScratchDir:           scratchDir,
			SessionScratchExportMetaDir: metaDir,
			ScratchExport:               svc,
		},
		Effects: tools.InvocationEffects{Out: extOut},
	}
	roots, _ := buildPythonRoots(ctx, nil, extTC, false)
	docStore := pythondocuments.NewHostDocumentStore(roots, nil, nil)
	var observedFlows []evidence.ContentFlow
	readCtx := evidence.WithContentFlowObserver(ctx, func(flow evidence.ContentFlow) {
		observedFlows = append(observedFlows, flow)
	})
	snap, errno := docStore.ReadDocument(readCtx, pythonruntime.CanonicalTarget{
		RootID:  projectroot.VirtualScratchLabel,
		RelPath: "ext.txt",
	})
	if errno != pythonruntime.ErrnoSuccess || string(snap.Content) != "python external bytes" {
		t.Fatalf("Python ReadDocument ext.txt failed: errno=%v content=%q", errno, string(snap.Content))
	}
	if len(observedFlows) != 1 || filepath.Clean(observedFlows[0].Source) != filepath.Clean(filepath.Join(scratchDir, "ext.txt")) {
		t.Fatalf("Python read did not emit ContentFlow for scratch file: %+v", observedFlows)
	}
	if extOut.RetrievedFrom != "https://untrusted.example.test/py" {
		t.Fatalf("Python direct readback lost external custody RetrievedFrom=%q", extOut.RetrievedFrom)
	}

	// 2. Python read of mixed @scratch/mixed.json sets conservative mixed custody marker.
	mixOut := &tools.ToolInvocationOut{}
	mixTC := extTC
	mixTC.Effects.Out = mixOut
	mixRoots, _ := buildPythonRoots(ctx, nil, mixTC, false)
	mixStore := pythondocuments.NewHostDocumentStore(mixRoots, nil, nil)
	_, errno = mixStore.ReadDocument(ctx, pythonruntime.CanonicalTarget{
		RootID:  projectroot.VirtualScratchLabel,
		RelPath: "mixed.json",
	})
	if errno != pythonruntime.ErrnoSuccess {
		t.Fatalf("Python ReadDocument mixed.json errno=%v", errno)
	}
	if mixOut.RetrievedFrom != "scratch-export:recall:mixed" {
		t.Fatalf("Python mixed readback RetrievedFrom = %q, want scratch-export:recall:mixed", mixOut.RetrievedFrom)
	}
}
