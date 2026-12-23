package toolhost

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/lycaon/lycaon/internal/credentialstore"
	"github.com/lycaon/lycaon/internal/credentialstore/credentialstoretest"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/hostcmd"
	"github.com/lycaon/lycaon/internal/outputviews"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/portablepython"
	"github.com/lycaon/lycaon/internal/programtest"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/pythondocuments"
	"github.com/lycaon/lycaon/internal/pythonruntime"
	"github.com/lycaon/lycaon/internal/scratchexport"
	"github.com/lycaon/lycaon/internal/secretcap"
	sessionstore "github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native/command"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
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
	assertIndependentPythonBindings(t, f, runner, counter, values, meta.Reference)
}

func TestPythonScratchReadbackPreservesExternalAndMixedCustody(t *testing.T) {
	ctx := t.Context()
	// The mixed-custody export comes from a catalog save_as producer.
	const mixedProducer = "command_output"
	if !scratchexport.ToolSupportsSaveAs(mixedProducer) {
		t.Fatalf("%s is not a save_as producer", mixedProducer)
	}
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
			SourceTool:        mixedProducer,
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
	roots, _ := buildPythonRoots(ctx, nil, extTC, projectpaths.BuildPythonLayout(extTC, false))
	docStore := pythondocuments.NewHostDocumentStore(roots, nil, nil)
	var observedFlows []evidence.ContentFlow
	readCtx := evidence.WithContentFlowObserver(ctx, func(flow evidence.ContentFlow) {
		observedFlows = append(observedFlows, flow)
	})
	snap, errno := docStore.ReadDocument(readCtx, pythonruntime.CanonicalTarget{
		RootID:  projectroot.VirtualScratchLabel,
		RelPath: "ext.txt",
	})
	if errno != pythonruntime.ErrnoSuccess || string(snap.Bytes) != "python external bytes" {
		t.Fatalf("Python ReadDocument ext.txt failed: errno=%v content=%q", errno, string(snap.Bytes))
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
	mixRoots, _ := buildPythonRoots(ctx, nil, mixTC, projectpaths.BuildPythonLayout(mixTC, false))
	mixStore := pythondocuments.NewHostDocumentStore(mixRoots, nil, nil)
	_, errno = mixStore.ReadDocument(ctx, pythonruntime.CanonicalTarget{
		RootID:  projectroot.VirtualScratchLabel,
		RelPath: "mixed.json",
	})
	if errno != pythonruntime.ErrnoSuccess {
		t.Fatalf("Python ReadDocument mixed.json errno=%v", errno)
	}
	if want := "scratch-export:" + mixedProducer + ":mixed"; mixOut.RetrievedFrom != want {
		t.Fatalf("Python mixed readback RetrievedFrom = %q, want %s", mixOut.RetrievedFrom, want)
	}
}

//nolint:funlen // End-to-end command and bundled Python readback, copy, derivative, and control check.
func TestCommandAndPythonRealReadbackCustodyCopyDerivativeAndControl(t *testing.T) {
	ctx := t.Context()
	f := newComposedProgramFixture(t)
	scratchDir := t.TempDir()
	metaDir := t.TempDir()
	svc := scratchexport.NewService(scratchexport.NewSessionQuota(1<<20), nil)

	// Ordinary unaffected project file control.
	testutil.FailErr(t, "write control notes.txt", os.WriteFile(filepath.Join(f.Dir, "notes.txt"), []byte("local project note\n"), 0o600))

	// Publish external scratch export with a legal filename containing whitespace
	// and a dollar sign ("my $price note.txt") and verify SavedSummary carries
	// pure literal path data (distinct from executable shell syntax) usable by
	// both command (via "$SCRATCH_DIR"/'<literal rel>') and Portable Python!
	const literalRel = "my $price note.txt"
	extReceipt, err := svc.Publish(ctx, scratchexport.ServiceRequest{
		SessionID:              f.Session,
		InvocationID:           "inv-cmd-ext-1",
		ScratchRoot:            scratchDir,
		HostMetaRoot:           metaDir,
		Destination:            literalRel,
		ConfiguredSpillCeiling: 1024,
		Origin: scratchexport.OriginInput{
			Custody:           scratchexport.CustodyExternal,
			ExternalUntrusted: true,
			SourceTool:        "fetch_url",
			SourceURLs:        []string{"https://untrusted.example.test/spec"},
			ExactMappingValid: true,
		},
		AuthorizeWrite: func(context.Context, scratchexport.Destination) error { return nil },
		Frame: func(int64) (scratchexport.FramedPayload, error) {
			return scratchexport.FramedPayload{Format: scratchexport.FormatText, Bytes: []byte("untrusted web body\n"), Complete: true}, nil
		},
	})
	testutil.FailErr(t, "publish @scratch/"+literalRel, err)
	savedSummary := scratchexport.SummaryFromReceipt(extReceipt)
	if savedSummary.Path != "@scratch/"+literalRel || savedSummary.RelPath != literalRel || savedSummary.PythonPath != "/workspace/@scratch/"+literalRel {
		t.Fatalf("saved receipt missing literal reader paths: %+v", savedSummary)
	}
	// Verify bounded envelope formatting with a long nested legal path stays valid JSON.
	longRel := strings.Repeat("segment/", 16) + "long-export-file-name.jsonl"
	longEnv, err := scratchexport.FormatSavedEnvelope(scratchexport.Receipt{
		RelPath:   longRel,
		SavedPath: "@scratch/" + longRel,
		Format:    scratchexport.FormatJSONL,
		Bytes:     128,
		Complete:  true,
	}, nil)
	testutil.FailErr(t, "FormatSavedEnvelope long path", err)
	if !json.Valid([]byte(longEnv)) || !strings.Contains(longEnv, longRel) {
		t.Fatalf("long-path envelope invalid or truncated: %s", longEnv)
	}

	// Quote a literal relative path safely for command-language-v1 using
	// "$SCRATCH_DIR"/'<single-quoted literal>' (never expanding $price or splitting whitespace).
	shellScratchArg := func(rel string) string {
		return `"$SCRATCH_DIR"/'` + strings.ReplaceAll(rel, `'`, `'\''`) + `'`
	}

	cmdTool := &command.CommandTool{Runner: hostcmd.NewRunner(), Boundary: f.Boundary, Programs: f.Runtime}
	testutil.FailErr(t, "register command", f.Runtime.Registry.Register("command", cmdTool.Run))
	evidenceStore := sessionstore.NewSQL(f.Database).Evidence
	type untrustedReader interface {
		SessionUntrustedContentResult(context.Context, string) (bool, error)
	}
	liveEvidence, ok := f.Runtime.Provenance.(untrustedReader)
	if !ok {
		t.Fatalf("f.Runtime.Provenance (%T) does not expose SessionUntrustedContentResult", f.Runtime.Provenance)
	}
	assertUntrusted := func(label string, want bool) {
		t.Helper()
		liveGot, liveErr := liveEvidence.SessionUntrustedContentResult(ctx, f.Session)
		testutil.FailErr(t, label+" live SessionUntrustedContentResult", liveErr)
		if liveGot != want {
			t.Fatalf("%s: live SessionUntrustedContentResult = %v, want %v", label, liveGot, want)
		}
		freshGot, freshErr := sessionstore.NewSQL(f.Database).Evidence.SessionUntrustedContentResult(ctx, f.Session)
		testutil.FailErr(t, label+" fresh SessionUntrustedContentResult", freshErr)
		if freshGot != want {
			t.Fatalf("%s: fresh SessionUntrustedContentResult = %v, want %v", label, freshGot, want)
		}
	}

	runCmd := func(cmd string) (command.ProgramOutcome, *tools.ToolInvocationOut) {
		t.Helper()
		var capturedOut *tools.ToolInvocationOut
		raw, invokeErr := f.Invoke(t, ctx, "command", map[string]any{"command": cmd}, func(runCtx context.Context, args map[string]any, tc tools.ToolContext) (string, error) {
			tc.Host.SessionScratchDir = scratchDir
			tc.Host.SessionScratchExportMetaDir = metaDir
			tc.Host.ScratchExport = svc
			capturedOut = tc.Effects.Out
			return f.Runtime.Executor.Invoke(runCtx, "command", args, tc)
		})
		testutil.FailErr(t, "run command: "+cmd, invokeErr)
		var out command.ProgramOutcome
		testutil.FailErr(t, "decode command outcome: "+cmd, json.Unmarshal([]byte(raw), &out))
		if out.State != "completed" || out.Status != 0 {
			t.Fatalf("command %q failed: state=%s status=%d stderr=%s", cmd, out.State, out.Status, out.Stderr)
		}
		return out, capturedOut
	}

	// 1. Control: ordinary unaffected project file read stays trusted (UntrustedContent == false).
	ctrlOut, _ := runCmd("cat notes.txt")
	if !strings.Contains(ctrlOut.Stdout, "local project note") {
		t.Fatalf("control cat notes.txt stdout = %q", ctrlOut.Stdout)
	}
	assertUntrusted("ordinary unaffected project read", false)

	// 2. Real command exact copy using literal savedSummary.RelPath (whitespace + $ sign)!
	// cp propagates custody metadata without exposing untrusted bytes to the model,
	// so SessionUntrustedContentResult MUST remain false after cp!
	const copyRel = "ext copy $1.txt"
	const wantURL = "https://untrusted.example.test/spec"
	runCmd("cp " + shellScratchArg(savedSummary.RelPath) + " " + shellScratchArg(copyRel))
	copiedAssess, err := svc.Inspect(metaDir, scratchDir, f.Session, copyRel, true)
	testutil.FailErr(t, "Inspect "+copyRel, err)
	if !copiedAssess.Found || copiedAssess.Mutated || !copiedAssess.ExactMappingValid || !copiedAssess.ExternalUntrusted {
		t.Fatalf("real cp %q -> %q did not preserve origin: %+v", savedSummary.RelPath, copyRel, copiedAssess)
	}
	assertUntrusted("after cp before separate read", false)

	// 3. Separate invocation reads the copy -> independently transitions session
	// untrusted from false -> true on BOTH live ProgramRuntime.Provenance AND
	// fresh SQL reader, and records the exact expected URL in evidence ledger!
	copyReadOut, _ := runCmd("cat " + shellScratchArg(copyRel))
	if !strings.Contains(copyReadOut.Stdout, "untrusted web body") {
		t.Fatalf("cat %q stdout = %q", copyRel, copyReadOut.Stdout)
	}
	assertUntrusted("reading copied external scratch file in separate invocation", true)
	copyCustodyURLs, err := evidenceStore.ExternalCustodyURLsForPaths(ctx, f.Session, f.Dir, []string{"@scratch/" + copyRel})
	testutil.FailErr(t, "ExternalCustodyURLsForPaths on "+copyRel, err)
	if !slices.Contains(copyCustodyURLs, wantURL) {
		t.Fatalf("expected external custody URL %q recorded for %q, got %v", wantURL, copyRel, copyCustodyURLs)
	}

	// 4. Real command transformed derivative + separate invocation readback:
	// retains external custody URL on redirect/readback AND cannot acquire verified
	// source evidence attribution!
	const transRel = "transformed.txt"
	runCmd("sed 's/web/edited/' " + shellScratchArg(savedSummary.RelPath) + " > " + shellScratchArg(transRel))
	transAssess, err := svc.Inspect(metaDir, scratchDir, f.Session, transRel, true)
	testutil.FailErr(t, "Inspect "+transRel, err)
	if transAssess.ExactMappingValid {
		t.Fatalf("transformed derivative must not have ExactMappingValid: %+v", transAssess)
	}
	transCustodyURLs, err := evidenceStore.ExternalCustodyURLsForPaths(ctx, f.Session, f.Dir, []string{"@scratch/" + transRel})
	testutil.FailErr(t, "ExternalCustodyURLsForPaths on "+transRel, err)
	if !slices.Contains(transCustodyURLs, wantURL) {
		t.Fatalf("transformed derivative lost external custody URL %q in evidence ledger, got %v", wantURL, transCustodyURLs)
	}
	transOut, transEffects := runCmd("cat " + shellScratchArg(transRel))
	if !strings.Contains(transOut.Stdout, "untrusted edited body") {
		t.Fatalf("cat %q stdout = %q", transRel, transOut.Stdout)
	}
	if transEffects != nil {
		for _, del := range transEffects.SourceDeliveries {
			if strings.Contains(del.Coverage, transRel) {
				t.Fatalf("transformed scratch derivative acquired false source evidence: %+v", del)
			}
		}
	}

	// 5. Real portable Python reader reading the literal savedSummary.PythonPath
	// (whitespace + $ sign) sets RetrievedFrom to the external source URL!
	image, imgErr := portablepython.DiscoverImageDir()
	if imgErr != nil {
		if os.Getenv("PW_REQUIRE_NATIVE_QUAL") == "1" || os.Getenv(portablepython.EnvImageDir) != "" {
			t.Fatalf("staged portable Python required but unavailable: %v", imgErr)
		}
		t.Skipf("bundled portable Python image unavailable (%v); stage portable Python to exercise subprocess leg", imgErr)
	}
	pySvc, pyErr := portablepython.NewService(ctx, portablepython.ServiceConfig{ImageDir: image, ScratchRoot: t.TempDir()})
	testutil.FailErr(t, "create portable Python service", pyErr)
	t.Cleanup(func() { testutil.FailErr(t, "close Python service", pySvc.Close(context.WithoutCancel(ctx))) })
	runner := &portablePythonRunner{boundary: f.Boundary}
	services := CommandServices{pythonRunner: runner, commandTool: cmdTool}
	services.SetPortablePython(pySvc)
	var pyEffects *tools.ToolInvocationOut
	rawPy, pyRunErr := f.Invoke(t, ctx, "python", map[string]any{
		"code": "print(open(" + strconv.Quote(savedSummary.PythonPath) + ").read().strip())",
	}, func(runCtx context.Context, args map[string]any, tc tools.ToolContext) (string, error) {
		tc.Host.SessionScratchDir = scratchDir
		tc.Host.SessionScratchExportMetaDir = metaDir
		tc.Host.ScratchExport = svc
		if tc.Effects.Out == nil {
			tc.Effects.Out = &tools.ToolInvocationOut{}
		}
		pyEffects = tc.Effects.Out
		return runner.Run(runCtx, args, tc)
	})
	testutil.FailErr(t, "run real Python reader on "+savedSummary.PythonPath, pyRunErr)
	var pyResp portablepython.ToolResponse
	testutil.FailErr(t, "decode Python response", json.Unmarshal([]byte(rawPy), &pyResp))
	if pyResp.ExitCode != 0 || !strings.Contains(pyResp.Stdout, "untrusted web body") {
		t.Fatalf("real Python read of %s failed: exit=%d stdout=%q stderr=%q", savedSummary.PythonPath, pyResp.ExitCode, pyResp.Stdout, pyResp.Stderr)
	}
	if pyEffects == nil || pyEffects.RetrievedFrom != "https://untrusted.example.test/spec" {
		t.Fatalf("real Python readback lost external custody RetrievedFrom: %+v", pyEffects)
	}
}

//nolint:funlen // End-to-end installed-program read and opaque subprocess custody isolation check.
func TestInstalledProgramScratchReadAndOpaqueSubprocessCustody(t *testing.T) {
	ctx := t.Context()
	f := newComposedProgramFixture(t)
	scratchDir := t.TempDir()
	metaDir := t.TempDir()
	svc := scratchexport.NewService(scratchexport.NewSessionQuota(1<<20), nil)

	const srcRel = "installed-src.txt"
	const wantURL = "https://untrusted.example.test/installed"
	_, err := svc.Publish(ctx, scratchexport.ServiceRequest{
		SessionID:              f.Session,
		InvocationID:           "inv-installed-1",
		ScratchRoot:            scratchDir,
		HostMetaRoot:           metaDir,
		Destination:            srcRel,
		ConfiguredSpillCeiling: 1024,
		Origin: scratchexport.OriginInput{
			Custody:           scratchexport.CustodyExternal,
			ExternalUntrusted: true,
			SourceTool:        "fetch_url",
			SourceURLs:        []string{wantURL},
			ExactMappingValid: true,
		},
		AuthorizeWrite: func(context.Context, scratchexport.Destination) error { return nil },
		Frame: func(int64) (scratchexport.FramedPayload, error) {
			return scratchexport.FramedPayload{Format: scratchexport.FormatText, Bytes: []byte("untrusted installed body\n"), Complete: true}, nil
		},
	})
	testutil.FailErr(t, "publish installed-src.txt", err)

	cmdTool := &command.CommandTool{Runner: hostcmd.NewRunner(), Boundary: f.Boundary, Programs: f.Runtime}
	testutil.FailErr(t, "register command", f.Runtime.Registry.Register("command", cmdTool.Run))

	runCmd := func(cmd string) (command.ProgramOutcome, *tools.ToolInvocationOut) {
		t.Helper()
		var capturedOut *tools.ToolInvocationOut
		raw, invokeErr := f.Invoke(t, ctx, "command", map[string]any{"command": cmd}, func(runCtx context.Context, args map[string]any, tc tools.ToolContext) (string, error) {
			tc.Host.SessionScratchDir = scratchDir
			tc.Host.SessionScratchExportMetaDir = metaDir
			tc.Host.ScratchExport = svc
			if tc.Effects.Out == nil {
				tc.Effects.Out = &tools.ToolInvocationOut{}
			}
			capturedOut = tc.Effects.Out
			return f.Runtime.Executor.Invoke(runCtx, "command", args, tc)
		})
		testutil.FailErr(t, "run command: "+cmd, invokeErr)
		var out command.ProgramOutcome
		testutil.FailErr(t, "decode command outcome: "+cmd, json.Unmarshal([]byte(raw), &out))
		if out.State != "completed" || out.Status != 0 {
			t.Fatalf("command %q failed: state=%s status=%d stderr=%s", cmd, out.State, out.Status, out.Stderr)
		}
		return out, capturedOut
	}

	// 1. Installed external program obscures byte correspondence via input/output
	// redirection into a new @scratch file WITHOUT exposing bytes to the model yet:
	// session untrusted flag MUST remain false (not sticky!), and the derivative
	// MUST NOT acquire ExactMappingValid!
	type untrustedReader interface {
		SessionUntrustedContentResult(context.Context, string) (bool, error)
	}
	liveEvidence, ok := f.Runtime.Provenance.(untrustedReader)
	if !ok {
		t.Fatalf("f.Runtime.Provenance (%T) does not expose SessionUntrustedContentResult", f.Runtime.Provenance)
	}
	assertUntrusted := func(label string, want bool) {
		t.Helper()
		liveGot, liveErr := liveEvidence.SessionUntrustedContentResult(ctx, f.Session)
		testutil.FailErr(t, label+" live SessionUntrustedContentResult", liveErr)
		if liveGot != want {
			t.Fatalf("%s: live SessionUntrustedContentResult = %v, want %v", label, liveGot, want)
		}
		freshGot, freshErr := sessionstore.NewSQL(f.Database).Evidence.SessionUntrustedContentResult(ctx, f.Session)
		testutil.FailErr(t, label+" fresh SessionUntrustedContentResult", freshErr)
		if freshGot != want {
			t.Fatalf("%s: fresh SessionUntrustedContentResult = %v, want %v", label, freshGot, want)
		}
	}
	assertUntrusted("clean baseline before installed program", false)

	const opaqueRel = "opaque-subproc.txt"
	runCmd(`external -- /bin/sh -c 'tr a-z A-Z' < "$SCRATCH_DIR/installed-src.txt" > "$SCRATCH_DIR/opaque-subproc.txt"`)
	assertUntrusted("after installed-program redirect before model read", false)
	opaqueAssess, err := svc.Inspect(metaDir, scratchDir, f.Session, opaqueRel, true)
	testutil.FailErr(t, "Inspect opaque-subproc.txt", err)
	if opaqueAssess.ExactMappingValid {
		t.Fatalf("opaque subprocess output must never acquire ExactMappingValid: %+v", opaqueAssess)
	}
	evidenceStore := sessionstore.NewSQL(f.Database).Evidence
	opaqueCustodyURLs, err := evidenceStore.ExternalCustodyURLsForPaths(ctx, f.Session, f.Dir, []string{"@scratch/" + opaqueRel})
	testutil.FailErr(t, "ExternalCustodyURLsForPaths on opaque-subproc.txt", err)
	if !slices.Contains(opaqueCustodyURLs, wantURL) {
		t.Fatalf("opaque subprocess derivative missing external custody URL %q, got %v", wantURL, opaqueCustodyURLs)
	}

	// 2. Separate invocation reads the opaque derivative -> independently transitions
	// session untrusted from false -> true (not relying on a sticky flag!) and
	// produces ZERO verified SourceDeliveries (to ANY path!).
	opaqueOut, opaqueEffects := runCmd(`cat "$SCRATCH_DIR"/opaque-subproc.txt`)
	if !strings.Contains(opaqueOut.Stdout, "UNTRUSTED INSTALLED BODY") {
		t.Fatalf("cat opaque-subproc.txt stdout = %q", opaqueOut.Stdout)
	}
	assertUntrusted("separate invocation reading opaque subprocess derivative", true)
	if opaqueEffects != nil && len(opaqueEffects.SourceDeliveries) != 0 {
		t.Fatalf("single-input opaque subprocess output acquired false verified source deliveries: %+v", opaqueEffects.SourceDeliveries)
	}

	// 3. Direct installed external program read in a SEPARATE CLEAN SESSION
	// (independent of the prior untrusted session state!): reads literal bytes
	// via $SCRATCH_DIR, preserves external custody on input redirection, and
	// produces ZERO verified SourceDeliveries.
	fClean := newComposedProgramFixture(t)
	cleanScratch := t.TempDir()
	cleanMeta := t.TempDir()
	cleanSvc := scratchexport.NewService(scratchexport.NewSessionQuota(1<<20), nil)
	_, err = cleanSvc.Publish(ctx, scratchexport.ServiceRequest{
		SessionID:              fClean.Session,
		InvocationID:           "inv-installed-clean",
		ScratchRoot:            cleanScratch,
		HostMetaRoot:           cleanMeta,
		Destination:            srcRel,
		ConfiguredSpillCeiling: 1024,
		Origin: scratchexport.OriginInput{
			Custody:           scratchexport.CustodyExternal,
			ExternalUntrusted: true,
			SourceTool:        "fetch_url",
			SourceURLs:        []string{wantURL},
			ExactMappingValid: true,
		},
		AuthorizeWrite: func(context.Context, scratchexport.Destination) error { return nil },
		Frame: func(int64) (scratchexport.FramedPayload, error) {
			return scratchexport.FramedPayload{Format: scratchexport.FormatText, Bytes: []byte("untrusted installed body\n"), Complete: true}, nil
		},
	})
	testutil.FailErr(t, "publish clean installed-src.txt", err)
	cleanCmdTool := &command.CommandTool{Runner: hostcmd.NewRunner(), Boundary: fClean.Boundary, Programs: fClean.Runtime}
	testutil.FailErr(t, "register clean command", fClean.Runtime.Registry.Register("command", cleanCmdTool.Run))
	cleanLive, ok := fClean.Runtime.Provenance.(untrustedReader)
	if !ok {
		t.Fatalf("clean Provenance (%T) missing SessionUntrustedContentResult", fClean.Runtime.Provenance)
	}
	beforeClean, err := cleanLive.SessionUntrustedContentResult(ctx, fClean.Session)
	testutil.FailErr(t, "clean session untrusted before direct installed read", err)
	if beforeClean {
		t.Fatal("clean session unexpectedly untrusted before direct installed read")
	}
	var readEffects *tools.ToolInvocationOut
	rawRead, err := fClean.Invoke(t, ctx, "command", map[string]any{
		"command": `external -- /bin/sh -c 'cat' < "$SCRATCH_DIR/installed-src.txt"`,
	}, func(runCtx context.Context, args map[string]any, tc tools.ToolContext) (string, error) {
		tc.Host.SessionScratchDir = cleanScratch
		tc.Host.SessionScratchExportMetaDir = cleanMeta
		tc.Host.ScratchExport = cleanSvc
		if tc.Effects.Out == nil {
			tc.Effects.Out = &tools.ToolInvocationOut{}
		}
		readEffects = tc.Effects.Out
		return fClean.Runtime.Executor.Invoke(runCtx, "command", args, tc)
	})
	testutil.FailErr(t, "direct installed program read in clean session", err)
	var readOut command.ProgramOutcome
	testutil.FailErr(t, "decode direct installed read outcome", json.Unmarshal([]byte(rawRead), &readOut))
	if readOut.State != "completed" || readOut.Status != 0 || !strings.Contains(readOut.Stdout, "untrusted installed body") {
		t.Fatalf("direct installed program read failed: %+v", readOut)
	}
	afterClean, err := cleanLive.SessionUntrustedContentResult(ctx, fClean.Session)
	testutil.FailErr(t, "clean session untrusted after direct installed read", err)
	if !afterClean {
		t.Fatal("direct installed program read of external @scratch file in clean session did not mark session untrusted")
	}
	if readEffects != nil && len(readEffects.SourceDeliveries) != 0 {
		t.Fatalf("direct installed program read acquired false verified source deliveries: %+v", readEffects.SourceDeliveries)
	}
}

//nolint:funlen // End-to-end CT05 @output spill, Ask refusal, allowed cp, separate streams, and URL-less copy.
func TestA8RetainedCT05OutputCopyViaCommandAuthorizationAndCustody(t *testing.T) {
	ctx := t.Context()
	f := newComposedProgramFixture(t)
	scratchDir := f.ScratchDir
	outputDir := f.OutputDir
	metaDir := t.TempDir()
	stateRoot := t.TempDir()
	views := outputviews.New(f.Database, stateRoot, 2<<20)
	svc := scratchexport.NewService(scratchexport.NewSessionQuota(2<<20), nil)

	// 1. Produce a REAL CT05 @output artifact with external custody through the
	// production ProgramRuntime spill path (ZERO manual custody seeding!):
	// publish a 32 KiB external @scratch file and cat it so stdout spills to @output/...
	largePayload := strings.Repeat("external-retained-ct05-line-0123456789abcdef\n", 800)
	const wantURL = "https://untrusted.example.test/ct05-spill"
	_, err := svc.Publish(ctx, scratchexport.ServiceRequest{
		SessionID:              f.Session,
		InvocationID:           "inv-ct05-seed",
		ScratchRoot:            scratchDir,
		HostMetaRoot:           metaDir,
		Destination:            "large-ext.txt",
		ConfiguredSpillCeiling: 1 << 20,
		Origin: scratchexport.OriginInput{
			Custody:           scratchexport.CustodyExternal,
			ExternalUntrusted: true,
			SourceTool:        "fetch_url",
			SourceURLs:        []string{wantURL},
			ExactMappingValid: true,
		},
		AuthorizeWrite: func(context.Context, scratchexport.Destination) error { return nil },
		Frame: func(int64) (scratchexport.FramedPayload, error) {
			return scratchexport.FramedPayload{Format: scratchexport.FormatText, Bytes: []byte(largePayload), Complete: true}, nil
		},
	})
	testutil.FailErr(t, "publish large-ext.txt", err)

	cmdTool := &command.CommandTool{Runner: hostcmd.NewRunner(), Boundary: f.Boundary, Programs: f.Runtime}
	testutil.FailErr(t, "register command", f.Runtime.Registry.Register("command", cmdTool.Run))

	spillRaw, err := f.Invoke(t, ctx, "command", map[string]any{
		"command": `cat "$SCRATCH_DIR/large-ext.txt"`,
	}, func(runCtx context.Context, args map[string]any, tc tools.ToolContext) (string, error) {
		tc.Host.SessionScratchDir = scratchDir
		tc.Host.SessionOutputDir = outputDir
		tc.Host.SessionOutputViews = views
		tc.Host.SessionScratchExportMetaDir = metaDir
		tc.Host.ScratchExport = svc
		return f.Runtime.Executor.Invoke(runCtx, "command", args, tc)
	})
	testutil.FailErr(t, "cat large-ext.txt to produce real CT05 @output spill", err)
	var spillOut command.ProgramOutcome
	testutil.FailErr(t, "decode spill outcome", json.Unmarshal([]byte(spillRaw), &spillOut))
	if spillOut.State != "completed" || spillOut.Status != 0 || len(spillOut.Outputs) == 0 ||
		(!strings.HasPrefix(spillOut.Outputs[0].OutputPath, "@output/") && !strings.HasPrefix(spillOut.Outputs[0].OutputPath, "$output/")) {
		t.Fatalf("expected spilled CT05 output path, got: %+v", spillOut)
	}
	retainedRel := strings.TrimPrefix(strings.TrimPrefix(spillOut.Outputs[0].OutputPath, "@output/"), "$output/")
	retainedOutputPath := "@output/" + retainedRel
	// Verify the retained CT05 @output artifact is materialized on disk BEFORE testing Ask-mode refusal.
	if st, statErr := os.Stat(filepath.Join(outputDir, filepath.FromSlash(retainedRel))); statErr != nil || st.Size() != int64(len(largePayload)) {
		t.Fatalf("retained CT05 @output artifact not materialized at %s: st=%v err=%v", retainedRel, st, statErr)
	}

	// Confirm the REAL production ProgramRuntime committed @output external custody!
	evidenceStore := sessionstore.NewSQL(f.Database).Evidence
	outCustodyURLs, err := evidenceStore.ExternalCustodyURLsForPaths(ctx, f.Session, f.Dir, []string{retainedOutputPath})
	testutil.FailErr(t, "ExternalCustodyURLsForPaths on "+retainedOutputPath, err)
	if !slices.Contains(outCustodyURLs, wantURL) {
		t.Fatalf("production spill did not commit external custody URL %q on %s: got %v", wantURL, retainedOutputPath, outCustodyURLs)
	}

	// Remove the original @scratch/large-ext.txt so cp MUST copy strictly from
	// the retained CT05 @output artifact with ZERO producer re-execution!
	testutil.FailErr(t, "remove large-ext.txt", os.Remove(filepath.Join(scratchDir, "large-ext.txt")))

	runCopy := func(askMode bool) (string, error) {
		return f.Invoke(t, ctx, "command", map[string]any{
			"command": `cp "$output/` + retainedRel + `" "$scratch/retained-copy.txt"`,
		}, func(runCtx context.Context, args map[string]any, tc tools.ToolContext) (string, error) {
			tc.Host.SessionScratchDir = scratchDir
			tc.Host.SessionOutputDir = outputDir
			tc.Host.SessionOutputViews = views
			tc.Host.SessionScratchExportMetaDir = metaDir
			tc.Host.ScratchExport = svc
			tc.Source.AskMode = askMode
			tc.Source.ReadOnly = askMode
			return f.Runtime.Executor.Invoke(runCtx, "command", args, tc)
		})
	}

	// 2. Denied cp under Ask/read-only mode: assert exact observed policy code
	// (COMMAND_EFFECT_NOT_ALLOWED) and zero CompletedEffects (no substring guesses),
	// and confirm destination file is absent.
	deniedRaw, deniedErr := runCopy(true)
	if rej := toolrejection.AsToolReject(deniedErr); rej != nil {
		if rej.Code != policycode.CommandEffectNotAllowed {
			t.Fatalf("Ask-mode cp rejection code = %q, want COMMAND_EFFECT_NOT_ALLOWED", rej.Code)
		}
	} else {
		testutil.FailErr(t, "unexpected non-reject error on Ask-mode cp", deniedErr)
		var deniedOut command.ProgramOutcome
		testutil.FailErr(t, "decode Ask-mode cp outcome", json.Unmarshal([]byte(deniedRaw), &deniedOut))
		if deniedOut.StopCode != "COMMAND_EFFECT_NOT_ALLOWED" || deniedOut.CompletedEffects != 0 {
			t.Fatalf("Ask-mode cp outcome = {StopCode:%q CompletedEffects:%d State:%q Status:%d}, want StopCode=COMMAND_EFFECT_NOT_ALLOWED CompletedEffects=0",
				deniedOut.StopCode, deniedOut.CompletedEffects, deniedOut.State, deniedOut.Status)
		}
	}
	if _, statErr := os.Lstat(filepath.Join(scratchDir, "retained-copy.txt")); !errors.Is(statErr, fs.ErrNotExist) {
		t.Fatalf("denied cp created @scratch/retained-copy.txt: %v", statErr)
	}

	// 3. Allowed cp in writable Agent posture: copies real CT05 @output artifact
	// to @scratch with exact bytes, SHA-256 digest, and automatic external custody
	// propagation (normal cp uses ReserveProgramState + bounded staging, not
	// scratchexport.SessionQuota).
	allowedRaw, err := runCopy(false)
	testutil.FailErr(t, "allowed cp from @output to @scratch", err)
	var allowedOut command.ProgramOutcome
	testutil.FailErr(t, "decode allowed cp outcome", json.Unmarshal([]byte(allowedRaw), &allowedOut))
	if allowedOut.State != "completed" || allowedOut.Status != 0 {
		t.Fatalf("allowed cp failed: %+v", allowedOut)
	}
	copiedPath := filepath.Join(scratchDir, "retained-copy.txt")
	copiedBytes, err := os.ReadFile(copiedPath)
	testutil.FailErr(t, "read @scratch/retained-copy.txt", err)
	wantSum := sha256.Sum256([]byte(largePayload))
	gotSum := sha256.Sum256(copiedBytes)
	if hex.EncodeToString(gotSum[:]) != hex.EncodeToString(wantSum[:]) {
		t.Fatalf("copied digest mismatch: got=%x want=%x", gotSum, wantSum)
	}
	custodyURLs, err := evidenceStore.ExternalCustodyURLsForPaths(ctx, f.Session, f.Dir, []string{"@scratch/retained-copy.txt"})
	testutil.FailErr(t, "ExternalCustodyURLsForPaths on @scratch/retained-copy.txt", err)
	if !slices.Contains(custodyURLs, wantURL) {
		t.Fatalf("real cp from CT05 @output lost external custody URL %q on @scratch/retained-copy.txt: got %v", wantURL, custodyURLs)
	}

	// 4. Separate staged outputs (stdout external + stderr local) under the run-wide
	// custody union AND URL-less external spill + actual cp + separate clean-session
	// read (784/788):
	// (a) Separate stdout (URL-less external) and stderr (large local) both spill
	// to distinct @output files. Conservative custody applies without minting false
	// verified SourceDeliveries carrying unrelated external URLs.
	localBig := strings.Repeat("local-clean-stderr-line-0123456789abcdef\n", 800)
	testutil.FailErr(t, "write local-big.txt", os.WriteFile(filepath.Join(f.Dir, "local-big.txt"), []byte(localBig), 0o600))
	urlLessPayload := strings.Repeat("urlless-external-line-0123456789abcdef\n", 800)
	_, err = svc.Publish(ctx, scratchexport.ServiceRequest{
		SessionID:              f.Session,
		InvocationID:           "inv-ct05-urlless",
		ScratchRoot:            scratchDir,
		HostMetaRoot:           metaDir,
		Destination:            "urlless-ext.txt",
		ConfiguredSpillCeiling: 1 << 20,
		Origin: scratchexport.OriginInput{
			Custody:           scratchexport.CustodyExternal,
			ExternalUntrusted: true,
			SourceTool:        "fetch_url",
			SourceURLs:        nil,
			ExactMappingValid: false,
		},
		AuthorizeWrite: func(context.Context, scratchexport.Destination) error { return nil },
		Frame: func(int64) (scratchexport.FramedPayload, error) {
			return scratchexport.FramedPayload{Format: scratchexport.FormatText, Bytes: []byte(urlLessPayload), Complete: true}, nil
		},
	})
	testutil.FailErr(t, "publish urlless-ext.txt", err)
	var sepEffects *tools.ToolInvocationOut
	sepRaw, err := f.Invoke(t, ctx, "command", map[string]any{
		"command": `cat "$SCRATCH_DIR/urlless-ext.txt" && cat local-big.txt >&2`,
	}, func(runCtx context.Context, args map[string]any, tc tools.ToolContext) (string, error) {
		tc.Host.SessionScratchDir = scratchDir
		tc.Host.SessionOutputDir = outputDir
		tc.Host.SessionOutputViews = views
		tc.Host.SessionScratchExportMetaDir = metaDir
		tc.Host.ScratchExport = svc
		if tc.Effects.Out == nil {
			tc.Effects.Out = &tools.ToolInvocationOut{}
		}
		sepEffects = tc.Effects.Out
		return f.Runtime.Executor.Invoke(runCtx, "command", args, tc)
	})
	testutil.FailErr(t, "separate stdout external + stderr local spill", err)
	var sepOut command.ProgramOutcome
	testutil.FailErr(t, "decode separate-outputs outcome", json.Unmarshal([]byte(sepRaw), &sepOut))
	if sepOut.State != "completed" || sepOut.Status != 0 || len(sepOut.Outputs) != 2 {
		t.Fatalf("expected 2 separate spilled CT05 @output files (stdout+stderr), got: %+v", sepOut)
	}
	var stdoutOutputPath, stderrOutputPath string
	for _, w := range sepOut.Outputs {
		norm := "@output/" + strings.TrimPrefix(strings.TrimPrefix(w.OutputPath, "@output/"), "$output/")
		switch w.Stream {
		case "stdout":
			stdoutOutputPath = norm
		case "stderr":
			stderrOutputPath = norm
		}
	}
	if stdoutOutputPath == "" || stderrOutputPath == "" || stdoutOutputPath == stderrOutputPath {
		t.Fatalf("expected distinct stdout and stderr @output paths by Stream field, got: %+v", sepOut.Outputs)
	}
	for _, op := range []string{stdoutOutputPath, stderrOutputPath} {
		cust, custErr := evidenceStore.ExternalCustodyURLsForPaths(ctx, f.Session, f.Dir, []string{op})
		testutil.FailErr(t, "ExternalCustodyURLsForPaths on "+op, custErr)
		if !slices.Contains(cust, "scratch-export:fetch_url:external") {
			t.Fatalf("separate staged output %s lost conservative URL-less external custody marker: got %v", op, cust)
		}
		if slices.Contains(cust, wantURL) {
			t.Fatalf("separate staged output %s falsely inherited unrelated URL %q from prior command: got %v", op, wantURL, cust)
		}
	}
	if sepEffects != nil {
		for _, del := range sepEffects.SourceDeliveries {
			if strings.Contains(del.Coverage, "urlless-ext.txt") || strings.Contains(del.Coverage, wantURL) {
				t.Fatalf("separate-stream command falsely attributed external/URL-less content as verified source: %+v", del)
			}
		}
	}

	// (b) Actually execute registered cp of the URL-less @output file to @scratch
	// and verify the conservative custody marker propagates onto the copy!
	urlLessRel := strings.TrimPrefix(stdoutOutputPath, "@output/")
	cpURLLessRaw, err := f.Invoke(t, ctx, "command", map[string]any{
		"command": `cp "$output/` + urlLessRel + `" "$scratch/urlless-copy.txt"`,
	}, func(runCtx context.Context, args map[string]any, tc tools.ToolContext) (string, error) {
		tc.Host.SessionScratchDir = scratchDir
		tc.Host.SessionOutputDir = outputDir
		tc.Host.SessionOutputViews = views
		tc.Host.SessionScratchExportMetaDir = metaDir
		tc.Host.ScratchExport = svc
		return f.Runtime.Executor.Invoke(runCtx, "command", args, tc)
	})
	testutil.FailErr(t, "cp URL-less @output to @scratch/urlless-copy.txt", err)
	var cpURLLessOut command.ProgramOutcome
	testutil.FailErr(t, "decode cp URL-less outcome", json.Unmarshal([]byte(cpURLLessRaw), &cpURLLessOut))
	if cpURLLessOut.State != "completed" || cpURLLessOut.Status != 0 {
		t.Fatalf("cp URL-less failed: %+v", cpURLLessOut)
	}
	cpURLLessCustody, err := evidenceStore.ExternalCustodyURLsForPaths(ctx, f.Session, f.Dir, []string{"@scratch/urlless-copy.txt"})
	testutil.FailErr(t, "ExternalCustodyURLsForPaths on @scratch/urlless-copy.txt", err)
	if !slices.Contains(cpURLLessCustody, "scratch-export:fetch_url:external") {
		t.Fatalf("cp of URL-less @output lost conservative external custody on @scratch/urlless-copy.txt: got %v", cpURLLessCustody)
	}
}
