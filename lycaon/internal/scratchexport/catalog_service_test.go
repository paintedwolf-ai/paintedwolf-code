package scratchexport

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/scratch"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolreach"
	"github.com/lycaon/lycaon/internal/toolschema"
	"github.com/lycaon/lycaon/internal/toolsurface"
)

// For every tool in the bundled catalog and every turn eligibility, live and
// deferred projection offer save_as exactly when the catalog declares the tool a
// producer and every gate holds, and strip a save_as already present otherwise.
func TestProjectSchemaFollowsCatalogProducersOverEveryEligibility(t *testing.T) {
	catalog, err := toolschema.LoadBundled()
	testutil.FailErr(t, "LoadBundled", err)
	declared := 0
	for name, entry := range catalog.Tools {
		if entry.SaveAs {
			declared++
		}
		if ToolSupportsSaveAs(name) != entry.SaveAs {
			t.Fatalf("tool %q: ToolSupportsSaveAs=%t, catalog save_as=%t", name, !entry.SaveAs, entry.SaveAs)
		}
		for mask := range 8 {
			elig := ProjectionEligibility{SessionScratchAccessible: mask&1 != 0, HasReader: mask&2 != 0, CanWriteScratch: mask&4 != 0}
			want := entry.SaveAs && mask == 7
			for _, prepopulated := range []bool{false, true} {
				props, _ := entry.Schema["properties"].(map[string]any)
				props = maps.Clone(props)
				if props == nil {
					props = map[string]any{}
				}
				schema := map[string]any{"type": "object", "properties": props}
				if prepopulated {
					schema["properties"].(map[string]any)[SaveAsArgName] = SaveAsPropertySchema()
				}
				live := ProjectSchema(name, schema, elig)
				deferred := ProjectDeferredSchemas(map[string]map[string]any{name: schema}, elig)[name]
				for label, got := range map[string]map[string]any{"live": live, "deferred": deferred} {
					_, has := got["properties"].(map[string]any)[SaveAsArgName]
					// A non-producer's schema is the tool's own; projection leaves it untouched.
					if want != has && (entry.SaveAs || !prepopulated) {
						t.Fatalf("%s %q %+v prepopulated=%t: save_as=%t, want %t", label, name, elig, prepopulated, has, want)
					}
				}
			}
		}
	}
	if declared == 0 {
		t.Fatal("bundled catalog declares no save_as producer")
	}
	// Absent, deferred, restricted (command without admitted file reader), and usable readers.
	if HasEffectiveReader(toolreach.Request{}) {
		t.Fatal("unknown request must not satisfy HasEffectiveReader")
	}
	if HasEffectiveReader(toolreach.Offered([]string{"read", "recall"})) {
		t.Fatal("read/recall must not satisfy HasEffectiveReader")
	}
	deferredCmd := toolreach.Freeze([]string{"request_tools"}, toolsurface.Compile([]string{"request_tools"}, []string{"command", "python"})).
		WithPrograms(func(name string) bool { return name == "cat" })
	if HasEffectiveReader(deferredCmd) {
		t.Fatal("deferred command/python must not satisfy HasEffectiveReader")
	}
	restrictedCmd := toolreach.Offered([]string{"command"}).WithPrograms(func(name string) bool { return name == "echo" })
	if HasEffectiveReader(restrictedCmd) {
		t.Fatal("callable command without admitted file reader must not satisfy HasEffectiveReader")
	}
	if HasEffectiveReader(toolreach.Offered([]string{"command"})) {
		t.Fatal("callable command with nil program table must not satisfy HasEffectiveReader")
	}
	usableCmd := toolreach.Offered([]string{"command"}).WithPrograms(func(name string) bool { return name == "cat" })
	if !HasEffectiveReader(usableCmd) || !HasEffectiveReader(toolreach.Offered([]string{"python"})) {
		t.Fatal("usable command reader or callable python must satisfy HasEffectiveReader")
	}
}

func TestServicePreflightFailClosedNilAuthorizerAndDestinationEffect(t *testing.T) {
	scratchRoot := t.TempDir()
	hostMetaRoot := t.TempDir()
	svc := NewService(NewSessionQuota(4096), nil)

	// Nil authorizer MUST fail closed (absent authority) BEFORE invoking Frame.
	frameCalled := false
	_, err := svc.Publish(context.Background(), ServiceRequest{
		SessionID:      "sess-nil-auth",
		InvocationID:   "inv-nil-auth-1",
		ScratchRoot:    scratchRoot,
		HostMetaRoot:   hostMetaRoot,
		Destination:    "out.json",
		AuthorizeWrite: nil,
		Frame: func(limit int64) (FramedPayload, error) {
			frameCalled = true
			return FrameText([]byte("nope"), limit, false, nil)
		},
	})
	if !errors.Is(err, ErrWriteNotAuthorized) {
		t.Fatalf("nil authorizer err = %v, want ErrWriteNotAuthorized", err)
	}
	if frameCalled {
		t.Fatalf("Frame ran despite nil authorizer")
	}

	// Ask/read-only write authorizer denies BEFORE invoking Frame.
	_, err = svc.Publish(context.Background(), ServiceRequest{
		SessionID:    "sess-ask",
		InvocationID: "inv-ask-1",
		ScratchRoot:  scratchRoot,
		HostMetaRoot: hostMetaRoot,
		Destination:  "out.json",
		AuthorizeWrite: func(context.Context, scratch.Destination) error {
			return ErrWriteNotAuthorized
		},
		Frame: func(limit int64) (FramedPayload, error) {
			frameCalled = true
			return FrameText([]byte("nope"), limit, false, nil)
		},
	})
	if !errors.Is(err, ErrWriteNotAuthorized) {
		t.Fatalf("read-only authorize err = %v, want ErrWriteNotAuthorized", err)
	}
	if frameCalled {
		t.Fatalf("Frame ran despite ErrWriteNotAuthorized")
	}

	// Traversal destination fails preflight before authorization/producer.
	allowAll := func(context.Context, scratch.Destination) error { return nil }
	if _, err := svc.Preflight(context.Background(), scratchRoot, hostMetaRoot, "../escape.json", allowAll); !errors.Is(err, ErrInvalidDestination) {
		t.Fatalf("traversal err = %v, want ErrInvalidDestination", err)
	}

	// DestinationEffect includes normalized path in preview, grant, conflict key, and audit.
	// Every producer's effect names its own tool in the grant identity.
	for producer := range producers() {
		eff, err := scratch.BuildDestinationEffect(producer, "@scratch/reports/findings.jsonl")
		testutil.FailErr(t, "BuildDestinationEffect "+producer, err)
		if eff.GrantIdentity != "save_as:"+producer+":@scratch/reports/findings.jsonl" ||
			!strings.Contains(eff.ApprovalPreview, producer) || eff.AuditFields["save_as_tool"] != producer {
			t.Fatalf("%s: unexpected DestinationEffect: %+v", producer, eff)
		}
	}
	eff, err := scratch.BuildDestinationEffect("command_output", "@scratch/reports/findings.jsonl")
	testutil.FailErr(t, "BuildDestinationEffect", err)
	if eff.NormalizedPath != "@scratch/reports/findings.jsonl" ||
		eff.BatchConflictKey != "scratch_write:@scratch/reports/findings.jsonl" ||
		!strings.Contains(eff.ApprovalPreview, "@scratch/reports/findings.jsonl") ||
		eff.AuditFields["save_as_normalized"] != "@scratch/reports/findings.jsonl" {
		t.Fatalf("unexpected DestinationEffect: %+v", eff)
	}

	// AttachExportFailure preserves original JSON result alongside export_error.
	attached := AttachExportFailure(`{"status":"ok","items":[1,2]}`, "@scratch/out.json", ErrQuotaExceeded)
	var parsed map[string]any
	testutil.FailErr(t, "unmarshal attached JSON", json.Unmarshal([]byte(attached), &parsed))
	if parsed["status"] != "ok" {
		t.Fatalf("original status lost: %+v", parsed)
	}
	expErr, ok := parsed["export_error"].(map[string]any)
	if !ok || expErr["code"] != "SCRATCH_EXPORT_QUOTA_EXCEEDED" {
		t.Fatalf("missing structured export_error: %+v", parsed)
	}
}
