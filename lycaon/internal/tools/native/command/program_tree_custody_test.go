package command

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/scratch"
	"github.com/lycaon/lycaon/internal/scratchexport"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/tools"
)

// A tree a network read filled earlier in the program holds custody for the
// files a later operation reads from it, until the program replaces one.
func TestProgramTreeCustodyReachesLaterReads(t *testing.T) {
	root := t.TempDir()
	run := &programRun{tc: tools.ToolContext{Source: tools.InvocationSource{Roots: []projectroot.RootRef{{ID: "r1", Path: root, IsPrimary: true}}}}}
	const origin = "https://git.example.test/org/repo.git"
	clone := run.beginOpTracker()
	clone.addExchange(evidence.ExchangeProvenance{External: true, ObservedURLs: []string{origin}, WrittenTrees: []string{filepath.Join(root, "repo")}})
	run.finishOpTracker(t.Context(), clone, outputStreamClass{}, false, outputStreamClass{}, false)

	inside := run.normalizeProvenancePath("", filepath.Join(root, "repo", "src", "main.go"))
	if urls := mustLookupCustody(t, run, []string{inside}); !slices.Equal(urls, []string{origin}) {
		t.Fatalf("file under the cloned tree: custody %v", urls)
	}
	outside := run.normalizeProvenancePath("", filepath.Join(root, "other.go"))
	if urls := mustLookupCustody(t, run, []string{outside}); len(urls) != 0 {
		t.Fatalf("file outside the tree held custody %v", urls)
	}
	run.clearCustodyFile(inside)
	if urls := mustLookupCustody(t, run, []string{inside}); len(urls) != 0 {
		t.Fatalf("replaced file kept the tree's custody %v", urls)
	}
}

// An owner that reads a store a network read filled, a Git repository's
// object store after a quiet fetch, delivers that custody to the streams it
// writes, and the files it fills from the store inherit it.
func TestContentFlowCarriesTheStoresCustody(t *testing.T) {
	root := t.TempDir()
	run := &programRun{tc: tools.ToolContext{Source: tools.InvocationSource{Roots: []projectroot.RootRef{{ID: "r1", Path: root, IsPrimary: true}}}}}
	const origin = "https://git.example.test/org/repo.git"
	objects := filepath.Join(root, "repo", ".git")
	fetch := run.beginOpTracker()
	fetch.addExchange(evidence.ExchangeProvenance{External: true, ObservedURLs: []string{origin}, WrittenTrees: []string{objects}})
	run.finishOpTracker(t.Context(), fetch, outputStreamClass{}, false, outputStreamClass{}, false)

	show := run.beginOpTracker()
	run.observeContentFlow(t.Context(), show, evidence.ContentFlow{Source: objects})
	if urls := mustLookupCustody(t, run, show.readPaths); !slices.Equal(urls, []string{origin}) {
		t.Fatalf("a read of the fetched store carries custody %v", urls)
	}
	run.finishOpTracker(t.Context(), show, outputStreamClass{}, false, outputStreamClass{}, false)

	merged := filepath.Join(root, "repo", "src", "main.go")
	merge := run.beginOpTracker()
	run.observeContentFlow(t.Context(), merge, evidence.ContentFlow{Source: objects, Files: []string{merged}})
	run.finishOpTracker(t.Context(), merge, outputStreamClass{}, false, outputStreamClass{}, false)
	if urls := mustLookupCustody(t, run, []string{run.normalizeProvenancePath("", merged)}); !slices.Equal(urls, []string{origin}) {
		t.Fatalf("a file merged from the fetched store: custody %v", urls)
	}

	local := run.beginOpTracker()
	run.observeContentFlow(t.Context(), local, evidence.ContentFlow{Source: filepath.Join(root, "own", ".git"), Files: []string{filepath.Join(root, "own", "a.go")}})
	run.finishOpTracker(t.Context(), local, outputStreamClass{}, false, outputStreamClass{}, false)
	if urls := mustLookupCustody(t, run, []string{run.normalizeProvenancePath("", filepath.Join(root, "own", "a.go"))}); len(urls) != 0 {
		t.Fatalf("a store no network read filled gave custody %v", urls)
	}
}

func TestScratchExportReadbackCustodyCopyMutationAndOpaque(t *testing.T) {
	ctx := t.Context()
	// The mixed-custody export comes from a catalog save_as producer.
	const mixedProducer = "command_output"
	if !scratchexport.ToolSupportsSaveAs(mixedProducer) {
		t.Fatalf("%s is not a save_as producer", mixedProducer)
	}
	catalog, err := toolcontract.ReadOnlyLanguageV1()
	testutil.FailErr(t, "catalog", err)
	projRoot := t.TempDir()
	scratchDir := t.TempDir()
	metaDir := t.TempDir()
	svc := scratchexport.NewService(scratchexport.NewSessionQuota(1<<20), nil)

	// 1. Publish verified external export (exact mapping valid) and mixed export.
	_, err = svc.Publish(ctx, scratchexport.ServiceRequest{
		SessionID:              "sess-cust",
		InvocationID:           "inv-ext-1",
		ScratchRoot:            scratchDir,
		HostMetaRoot:           metaDir,
		Destination:            "ext.txt",
		ConfiguredSpillCeiling: 1024,
		Origin: scratchexport.OriginInput{
			Custody:           scratchexport.CustodyExternal,
			ExternalUntrusted: true,
			SourceTool:        "fetch_url",
			SourceURLs:        []string{"https://untrusted.example.test/data"},
			ExactMappingValid: true,
		},
		AuthorizeWrite: func(context.Context, scratch.Destination) error { return nil },
		Frame: func(int64) (scratchexport.FramedPayload, error) {
			return scratchexport.FramedPayload{Format: scratchexport.FormatText, Bytes: []byte("untrusted web body\n"), Complete: true}, nil
		},
	})
	testutil.FailErr(t, "publish ext.txt", err)

	_, err = svc.Publish(ctx, scratchexport.ServiceRequest{
		SessionID:              "sess-cust",
		InvocationID:           "inv-mix-1",
		ScratchRoot:            scratchDir,
		HostMetaRoot:           metaDir,
		Destination:            "mixed.json",
		ConfiguredSpillCeiling: 1024,
		Origin: scratchexport.OriginInput{
			Custody:           scratchexport.CustodyMixed,
			ExternalUntrusted: true,
			SourceTool:        mixedProducer,
			ExactMappingValid: false,
		},
		AuthorizeWrite: func(context.Context, scratch.Destination) error { return nil },
		Frame: func(int64) (scratchexport.FramedPayload, error) {
			return scratchexport.FramedPayload{Format: scratchexport.FormatJSON, Bytes: []byte(`{"hits":[]}`), Complete: true}, nil
		},
	})
	testutil.FailErr(t, "publish mixed.json", err)

	makeRun := func() *programRun {
		return &programRun{
			catalog: catalog,
			tc: tools.ToolContext{
				Identity: tools.InvocationIdentity{SessionID: "sess-cust"},
				Source:   tools.InvocationSource{Roots: []projectroot.RootRef{{ID: "r1", Path: projRoot, IsPrimary: true}}},
				Host: tools.InvocationHost{
					SessionScratchDir:           scratchDir,
					SessionScratchExportMetaDir: metaDir,
					ScratchExport:               svc,
				},
			},
		}
	}

	// 2. Command readback of external & mixed scratch files retains external/mixed
	// untrusted classification when returned to the model!
	extRun := makeRun()
	extTracker := extRun.beginOpTracker()
	extRun.observeProvenanceFileRead(withOpTracker(ctx, extTracker), "", filepath.Join(scratchDir, "ext.txt"))
	extRun.finishOpTracker(ctx, extTracker, outputStreamClass{topLevel: true}, true, outputStreamClass{}, false)
	if !extRun.provenance.directExternalOutput || !slices.Contains(extRun.provenance.externalURLs, "https://untrusted.example.test/data") {
		t.Fatalf("external scratch readback lost untrusted classification: direct=%v urls=%v", extRun.provenance.directExternalOutput, extRun.provenance.externalURLs)
	}

	mixRun := makeRun()
	mixTracker := mixRun.beginOpTracker()
	mixRun.observeProvenanceFileRead(withOpTracker(ctx, mixTracker), "", filepath.Join(scratchDir, "mixed.json"))
	mixRun.finishOpTracker(ctx, mixTracker, outputStreamClass{topLevel: true}, true, outputStreamClass{}, false)
	if !mixRun.provenance.directExternalOutput || !slices.Contains(mixRun.provenance.externalURLs, "scratch-export:"+mixedProducer+":mixed") {
		t.Fatalf("mixed scratch readback lost untrusted classification: direct=%v urls=%v", mixRun.provenance.directExternalOutput, mixRun.provenance.externalURLs)
	}

	// 3. Observable exact copy (`cp @scratch/ext.txt @scratch/ext-copy.txt`) retains
	// exact origin + ExactMappingValid via DeriveFromCopy!
	cpRun := makeRun()
	srcAbs := filepath.Join(scratchDir, "ext.txt")
	dstAbs := filepath.Join(scratchDir, "ext-copy.txt")
	_, err = cpRun.invokeWithFileCustody(ctx, "cp", []commandprogram.PathTarget{
		{Path: srcAbs, Write: false},
		{Path: dstAbs, Write: true},
	}, func() (toolcontract.ProducerResult, error) {
		raw, readErr := os.ReadFile(srcAbs)
		if readErr != nil {
			return toolcontract.ProducerResult{Status: 1}, readErr
		}
		if writeErr := os.WriteFile(dstAbs, raw, 0o600); writeErr != nil {
			return toolcontract.ProducerResult{Status: 1}, writeErr
		}
		return toolcontract.ProducerResult{Status: 0}, nil
	})
	testutil.FailErr(t, "cp ext.txt -> ext-copy.txt", err)
	copiedAssess, err := svc.Inspect(metaDir, scratchDir, "sess-cust", "ext-copy.txt", true)
	testutil.FailErr(t, "Inspect ext-copy.txt", err)
	if !copiedAssess.Found || copiedAssess.Mutated || !copiedAssess.ExactMappingValid || !copiedAssess.ExternalUntrusted || !slices.Contains(copiedAssess.SourceURLs, "https://untrusted.example.test/data") {
		t.Fatalf("exact cp did not retain origin/exact mapping: %+v", copiedAssess)
	}

	// 4. Rename (`mv @scratch/ext-copy.txt @scratch/ext-moved.txt`) invalidates
	// ExactMappingValid while preserving conservative external custody!
	mvRun := makeRun()
	movedAbs := filepath.Join(scratchDir, "ext-moved.txt")
	_, err = mvRun.invokeWithFileCustody(ctx, "mv", []commandprogram.PathTarget{
		{Path: dstAbs, Write: false},
		{Path: movedAbs, Write: true},
	}, func() (toolcontract.ProducerResult, error) {
		if mvErr := os.Rename(dstAbs, movedAbs); mvErr != nil {
			return toolcontract.ProducerResult{Status: 1}, mvErr
		}
		return toolcontract.ProducerResult{Status: 0}, nil
	})
	testutil.FailErr(t, "mv ext-copy.txt -> ext-moved.txt", err)
	movedAssess, err := svc.Inspect(metaDir, scratchDir, "sess-cust", "ext-moved.txt", true)
	testutil.FailErr(t, "Inspect ext-moved.txt", err)
	if !movedAssess.Found || movedAssess.ExactMappingValid || !movedAssess.ExternalUntrusted {
		t.Fatalf("mv must invalidate ExactMappingValid while retaining ExternalUntrusted: %+v", movedAssess)
	}

	// 5. Mutation/substitution of ext.txt invalidates verified attribution while
	// preserving conservative ExternalUntrusted custody!
	testutil.FailErr(t, "mutate ext.txt", os.WriteFile(srcAbs, []byte("mutated bytes\n"), 0o600))
	mutAssess, err := svc.Inspect(metaDir, scratchDir, "sess-cust", "ext.txt", true)
	testutil.FailErr(t, "Inspect mutated ext.txt", err)
	if !mutAssess.Mutated || mutAssess.ExactMappingValid || !mutAssess.ExternalUntrusted {
		t.Fatalf("mutated file must lose ExactMappingValid and retain ExternalUntrusted: %+v", mutAssess)
	}

	// 6. Opaque subprocess output cannot acquire verified attribution!
	testutil.FailErr(t, "write opaque subprocess file", os.WriteFile(filepath.Join(scratchDir, "opaque.txt"), []byte("subprocess output\n"), 0o600))
	opaqueAssess, err := svc.Inspect(metaDir, scratchDir, "sess-cust", "opaque.txt", true)
	testutil.FailErr(t, "Inspect opaque.txt", err)
	if opaqueAssess.Found || opaqueAssess.ExactMappingValid {
		t.Fatalf("opaque subprocess output must never acquire verified attribution: %+v", opaqueAssess)
	}
}
