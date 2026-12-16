package contract

import (
	"context"
	"github.com/lycaon/lycaon/internal/recall/recallargs"
	"github.com/lycaon/lycaon/internal/scan"
	scannerfixture "github.com/lycaon/lycaon/internal/scan/scantest"
	"github.com/lycaon/lycaon/internal/tools/toolstest"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/recall"

	scancadence "github.com/lycaon/lycaon/internal/scan/cadence"
	scancfg "github.com/lycaon/lycaon/internal/scan/configuration"
	scantoolapi "github.com/lycaon/lycaon/internal/scan/toolapi"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testutil/scantest"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/toolschema"
	contractcheck "github.com/lycaon/lycaon/test/contract/internal/check"
)

func TestScanToolsContractAllowlistAndRegistration(t *testing.T) {
	cfg, err := toolstest.LoadToolsConfig()
	contractcheck.FailErr(t, "toolstest.LoadToolsConfig failed", err)
	allowed := map[string]bool{}
	for _, name := range cfg.Tools {
		allowed[name] = true
	}
	if !allowed["scan_pack"] {
		t.Fatalf("scan_pack missing from lycaon-tools.yaml")
	}
	for _, retired := range []string{"scan_list", "scan_summary", "scan_query", "scan_compare"} {
		if allowed[retired] {
			t.Fatalf("retired scan reader %s must not remain in lycaon-tools.yaml", retired)
		}
	}

	sqlDB := testdbfixture.Open(t, "store.db")

	schemas, err := toolschema.LoadSchemaDir(filepath.Join("..", "..", "..", "config", "packs", "painted-wolf", "platform", "tools", "schemas"))
	contractcheck.FailErr(t, "load scan tool schemas", err)
	reg, err := tools.NewCatalogRegistry(schemas)
	contractcheck.FailErr(t, "new catalog registry", err)
	scanStore := scan.NewSQLStore(sqlDB)
	coord := scantest.Coordinator(t, scanStore, nil)
	if err := scantoolapi.RegisterScanTools(reg, coord, scantoolapi.ResultViews{Reads: scanStore.Reads, FullPasses: scanStore.FullPasses}, &scannerfixture.MockRegistry{Scanner: &scannerfixture.MockScanner{}}, scancadence.New(scanStore, coord, &scannerfixture.MockRegistry{Scanner: &scannerfixture.MockScanner{}}, nil, scancfg.DefaultGatesConfig(), nil), nil, nil, nil); err != nil {
		contractcheck.FailErr(t, "scan.RegisterScanTools failed", err)
	}
	meta, ok := reg.Meta("scan_pack")
	if !ok {
		t.Fatal("scan_pack not registered")
	}
	if meta.ArgsSchema == nil {
		t.Fatal("scan_pack missing args schema")
	}
	enum := schemaCategoryEnum(t, meta.ArgsSchema)
	if !enum["security"] || !enum["lint"] {
		t.Fatalf("schema enum = %v, want catalog categories including security and lint", enum)
	}
	recordReg := recall.NewStockRecordRegistry()
	for _, view := range []string{"scan.list", "scan.summary", "scan.findings", "scan.compare"} {
		if _, ok := recordReg.OperationForView(view); !ok {
			t.Fatalf("recall record view %q not registered", view)
		}
	}
	allowAll := func(context.Context, recall.Caller, string) bool { return true }
	helpRes, err := recordReg.DispatchWithVisibilityAndGate(
		context.Background(),
		recall.Caller{SessionID: "contract"},
		allowAll,
		allowAll,
		func(context.Context, recall.Caller, string, string, map[string]any) error { return nil },
		recallargs.RecordRequest{
			View:   recall.RecordViewHelp,
			Params: map[string]any{"view": "scan.summary"},
		},
	)
	contractcheck.FailErr(t, "help(scan.summary)", err)
	summaryDetail, _ := helpRes.Data.(recall.HelpViewDetail)
	summaryMeta := tools.ToolMeta{ArgsSchema: summaryDetail.Schema}
	t.Run("registered selectors", func(t *testing.T) {
		assertScanSummarySelectors(t, summaryMeta.ArgsSchema)
	})
	t.Run("model-visible selectors", func(t *testing.T) {
		assertScanSummarySelectors(t, tools.ProjectProviderToolMeta(summaryMeta).ArgsSchema)
	})
}

func assertScanSummarySelectors(t *testing.T, schema map[string]any) {
	t.Helper()
	required, _ := toolschema.ArgFieldSummary(schema)
	if len(required) != 0 {
		t.Fatalf("scan_summary required = %v, want optional scan_ids and pass_id alternatives", required)
	}
	scanIDs := nestedSchema(t, schema, "properties", "scan_ids")
	if scanIDs["type"] != "array" || scanIDs["minItems"] != 1 || scanIDs["uniqueItems"] != true {
		t.Fatalf("scan_summary scan_ids = %v, want a unique nonempty array", scanIDs)
	}
	if items := nestedSchema(t, scanIDs, "items"); items["type"] != "string" {
		t.Fatalf("scan_summary scan_ids items = %v, want strings", items)
	}
	if passID := nestedSchema(t, schema, "properties", "pass_id"); passID["type"] != "string" {
		t.Fatalf("scan_summary pass_id = %v, want string", passID)
	}
	if schema["additionalProperties"] != false {
		t.Fatalf("scan_summary additionalProperties = %v, want false", schema["additionalProperties"])
	}
}
