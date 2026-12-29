package specsync

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/jsonvalue"
	"github.com/lycaon/lycaon/internal/session/workercompletion"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/toolschema"
	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
	"github.com/lycaon/lycaon/internal/workflow/validation"
	"github.com/lycaon/lycaon/internal/workflow/verdictcall"
	contractcheck "github.com/lycaon/lycaon/test/contract/internal/check"
	"github.com/lycaon/lycaon/test/contract/internal/wirespec"
)

func loadCoverageTestFixtures(t *testing.T) (*toolschema.Config, map[string]any) {
	t.Helper()
	root := contractcheck.RepoRoot(t)
	cfg, err := toolschema.LoadSchemaDir(filepath.Join(root, toolSchemasDir))
	if err != nil {
		t.Fatalf("load tool schemas: %v", err)
	}
	rawOpenAPI, err := os.ReadFile(filepath.Join(root, openAPIPath))
	if err != nil {
		t.Fatalf("read OpenAPI: %v", err)
	}
	parsed, err := wirespec.ParseSpec(rawOpenAPI)
	if err != nil {
		t.Fatalf("parse OpenAPI: %v", err)
	}
	var doc invariantOpenAPIDoc
	if err := parsed.Decode(&doc); err != nil {
		t.Fatalf("decode OpenAPI: %v", err)
	}
	wire := make(map[string]any, len(doc.Components.Schemas))
	for name, schema := range doc.Components.Schemas {
		wire[name] = schema
	}
	return cfg, wire
}

func TestCoverageToolSchemaMatchesWireAndRejectsDecoderIncompatibleDrift(t *testing.T) {
	cfg, wire := loadCoverageTestFixtures(t)
	for _, toolName := range []string{"submit_verdict", "complete_leg"} {
		meta, ok := cfg.ToolMeta(toolName)
		if !ok {
			t.Fatalf("%s schema missing", toolName)
		}
		if violations := compareCoverageToolSchemas(toolName, meta.ArgsSchema, wire); len(violations) > 0 {
			t.Fatalf("%s clean schema failed: %v", toolName, violations)
		}
	}

	// Drift 1: CoverageReview.revision changed to integer. Tool schema admits
	// numeric revision, actual decoders reject it, and shape check catches it.
	completeMeta, _ := cfg.ToolMeta("complete_leg")
	driftedRevision := jsonvalue.CloneMap(completeMeta.ArgsSchema)
	schemaChild(schemaChild(driftedRevision, "coverage_review"), "revision")["type"] = "integer"
	revArgs := map[string]any{
		"leg_status": "complete",
		"brief":      "Reviewed coverage scope",
		"coverage_review": map[string]any{
			"revision": 42,
			"assessments": []any{
				map[string]any{
					"id":             "gap-1",
					"disposition":    "covered",
					"reason":         "checked",
					"cited_evidence": []any{map[string]any{"handle": "read#1"}},
				},
			},
		},
	}
	if err := tools.ValidateToolArgs(driftedRevision, revArgs); err != nil {
		t.Fatalf("drifted revision schema should admit numeric revision, got %v", err)
	}
	if _, err := workercompletion.DecodeCompleteLegArgs(revArgs); err == nil {
		t.Fatalf("DecodeCompleteLegArgs unexpectedly accepted numeric revision")
	}
	rawReviewBytes, err := json.Marshal(revArgs["coverage_review"])
	if err != nil {
		t.Fatalf("marshal drifted review: %v", err)
	}
	if _, err := validation.ParseVerdictCoverage(
		workflowdef.ReviewLoopDef{VerdictSchema: map[string]string{"coverage": workflowdef.VerdictCoverageType}},
		map[string]string{"coverage": string(rawReviewBytes)},
	); err == nil {
		t.Fatalf("ParseVerdictCoverage unexpectedly accepted numeric revision")
	}
	violations := compareCoverageToolSchemas("complete_leg", driftedRevision, wire)
	assertViolationContains(t, violations, "complete_leg.coverage_review.revision")

	// Drift 2: CoverageAssessment.obligations[] item type changed to integer.
	driftedObligations := jsonvalue.CloneMap(completeMeta.ArgsSchema)
	assessment := schemaChild(schemaChild(schemaChild(driftedObligations, "coverage_review"), "assessments"), "items")
	schemaChild(schemaChild(assessment, "obligations"), "items")["type"] = "integer"
	oblArgs := map[string]any{
		"leg_status": "complete",
		"brief":      "Reviewed coverage scope",
		"coverage_review": map[string]any{
			"revision": "rev-1",
			"assessments": []any{
				map[string]any{
					"id":             "gap-1",
					"disposition":    "covered",
					"reason":         "checked",
					"obligations":    []any{1, 2},
					"cited_evidence": []any{map[string]any{"handle": "read#1"}},
				},
			},
		},
	}
	if err := tools.ValidateToolArgs(driftedObligations, oblArgs); err != nil {
		t.Fatalf("drifted obligations schema should admit integer obligations, got %v", err)
	}
	if _, err := workercompletion.DecodeCompleteLegArgs(oblArgs); err == nil {
		t.Fatalf("DecodeCompleteLegArgs unexpectedly accepted integer obligations")
	}
	rawOblBytes, err := json.Marshal(oblArgs["coverage_review"])
	if err != nil {
		t.Fatalf("marshal drifted obligations review: %v", err)
	}
	if _, err := validation.ParseVerdictCoverage(
		workflowdef.ReviewLoopDef{VerdictSchema: map[string]string{"coverage": workflowdef.VerdictCoverageType}},
		map[string]string{"coverage": string(rawOblBytes)},
	); err == nil {
		t.Fatalf("ParseVerdictCoverage unexpectedly accepted integer obligations")
	}
	violations = compareCoverageToolSchemas("complete_leg", driftedObligations, wire)
	assertViolationContains(t, violations, "complete_leg.coverage_review.assessments[].obligations[]")
}

func TestCoverageToolSchemaMissingOptionalAndNarrowingControls(t *testing.T) {
	cfg, wire := loadCoverageTestFixtures(t)
	completeMeta, _ := cfg.ToolMeta("complete_leg")

	// Missing optional control: omitting obligations passes both tool schema and decoders.
	validNoObligations := map[string]any{
		"leg_status": "complete",
		"brief":      "Reviewed coverage scope",
		"coverage_review": map[string]any{
			"revision": "rev-1",
			"assessments": []any{
				map[string]any{
					"id":             "gap-1",
					"disposition":    "covered",
					"reason":         "checked",
					"cited_evidence": []any{map[string]any{"handle": "read#1"}},
				},
			},
		},
	}
	if err := tools.ValidateToolArgs(completeMeta.ArgsSchema, validNoObligations); err != nil {
		t.Fatalf("valid payload without optional obligations rejected by schema: %v", err)
	}
	if _, err := workercompletion.DecodeCompleteLegArgs(validNoObligations); err != nil {
		t.Fatalf("valid payload without optional obligations rejected by DecodeCompleteLegArgs: %v", err)
	}
	rawBytes, err := json.Marshal(validNoObligations["coverage_review"])
	if err != nil {
		t.Fatalf("marshal valid review: %v", err)
	}
	if _, err := validation.ParseVerdictCoverage(
		workflowdef.ReviewLoopDef{VerdictSchema: map[string]string{"coverage": workflowdef.VerdictCoverageType}},
		map[string]string{"coverage": string(rawBytes)},
	); err != nil {
		t.Fatalf("valid payload without optional obligations rejected by ParseVerdictCoverage: %v", err)
	}

	// Legitimate narrower validation control: tighter bounds remain accepted.
	narrowed := jsonvalue.CloneMap(completeMeta.ArgsSchema)
	schemaChild(schemaChild(narrowed, "coverage_review"), "revision")["minLength"] = 3
	schemaChild(schemaChild(narrowed, "coverage_review"), "revision")["maxLength"] = 64
	assessment := schemaChild(schemaChild(schemaChild(narrowed, "coverage_review"), "assessments"), "items")
	schemaChild(assessment, "reason")["maxLength"] = 500
	schemaChild(assessment, "cited_evidence")["maxItems"] = 4
	if violations := compareCoverageToolSchemas("complete_leg", narrowed, wire); len(violations) > 0 {
		t.Fatalf("legitimate narrowing should pass, got: %v", violations)
	}

	// Submit verdict composed schema also passes clean check.
	submitMeta, _ := cfg.ToolMeta("submit_verdict")
	if _, err := verdictcall.Compose(submitMeta.ArgsSchema, workflowdef.ReviewLoopDef{
		VerdictSchema: map[string]string{"verdict": "ACCEPTED", "coverage": workflowdef.VerdictCoverageType},
	}, nil); err != nil {
		t.Fatalf("compose submit_verdict failed: %v", err)
	}
	if violations := compareCoverageToolSchemas("submit_verdict", submitMeta.ArgsSchema, wire); len(violations) > 0 {
		t.Fatalf("submit_verdict clean schema failed: %v", violations)
	}
}

func TestCoverageToolSchemaRejectsDisjunctionEnumRequiredAndRefErrors(t *testing.T) {
	cfg, wire := loadCoverageTestFixtures(t)
	completeMeta, _ := cfg.ToolMeta("complete_leg")

	t.Run("incompatible anyOf branch rejected", func(t *testing.T) {
		mut := jsonvalue.CloneMap(completeMeta.ArgsSchema)
		assessment := schemaChild(schemaChild(schemaChild(mut, "coverage_review"), "assessments"), "items")
		citedItem := schemaChild(schemaChild(assessment, "cited_evidence"), "items")
		citedItem["anyOf"] = []any{
			map[string]any{"required": []any{"handle"}},
			map[string]any{"type": "integer"},
		}
		violations := compareCoverageToolSchemas("complete_leg", mut, wire)
		assertViolationContains(t, violations, "cited_evidence[].anyOf[1]")
	})

	t.Run("enum drift rejected", func(t *testing.T) {
		mut := jsonvalue.CloneMap(completeMeta.ArgsSchema)
		assessment := schemaChild(schemaChild(schemaChild(mut, "coverage_review"), "assessments"), "items")
		schemaChild(assessment, "disposition")["enum"] = []any{"satisfied", "covered"}
		violations := compareCoverageToolSchemas("complete_leg", mut, wire)
		assertViolationContains(t, violations, "assessments[].disposition")
	})

	t.Run("malformed required entry rejected", func(t *testing.T) {
		mut := jsonvalue.CloneMap(completeMeta.ArgsSchema)
		schemaChild(mut, "coverage_review")["required"] = []any{"revision", 123}
		violations := compareCoverageToolSchemas("complete_leg", mut, wire)
		assertViolationContains(t, violations, "required[1]")
	})

	t.Run("unresolved wire ref rejected", func(t *testing.T) {
		mutWire := jsonvalue.CloneMap(wire)
		mutAssessment := jsonvalue.CloneMap(asMap(mutWire["CoverageAssessment"]))
		schemaChild(mutAssessment, "disposition")["$ref"] = "#/components/schemas/MissingEnum"
		mutWire["CoverageAssessment"] = mutAssessment
		violations := compareCoverageToolSchemas("complete_leg", completeMeta.ArgsSchema, mutWire)
		assertViolationContains(t, violations, "unresolved wire $ref")
	})

	t.Run("cyclic wire ref rejected", func(t *testing.T) {
		mutWire := jsonvalue.CloneMap(wire)
		mutWire["LoopA"] = map[string]any{"$ref": "#/components/schemas/LoopB"}
		mutWire["LoopB"] = map[string]any{"$ref": "#/components/schemas/LoopA"}
		mutAssessment := jsonvalue.CloneMap(asMap(mutWire["CoverageAssessment"]))
		schemaChild(mutAssessment, "disposition")["$ref"] = "#/components/schemas/LoopA"
		mutWire["CoverageAssessment"] = mutAssessment
		violations := compareCoverageToolSchemas("complete_leg", completeMeta.ArgsSchema, mutWire)
		assertViolationContains(t, violations, "cyclic wire $ref")
	})

	t.Run("flattened wire disposition still enforces named CoverageDisposition parity", func(t *testing.T) {
		mutWire := jsonvalue.CloneMap(wire)
		mutAssessment := jsonvalue.CloneMap(asMap(mutWire["CoverageAssessment"]))
		asMap(mutAssessment["properties"])["disposition"] = map[string]any{"type": "string"}
		mutWire["CoverageAssessment"] = mutAssessment

		mutTool := jsonvalue.CloneMap(completeMeta.ArgsSchema)
		assessment := schemaChild(schemaChild(schemaChild(mutTool, "coverage_review"), "assessments"), "items")
		schemaChild(assessment, "disposition")["enum"] = []any{"satisfied", "covered"}

		violations := compareCoverageToolSchemas("complete_leg", mutTool, mutWire)
		assertViolationContains(t, violations, "does not match CoverageDisposition")
	})

	t.Run("malformed wire property node rejected", func(t *testing.T) {
		mutWire := jsonvalue.CloneMap(wire)
		mutReview := jsonvalue.CloneMap(asMap(mutWire["CoverageReview"]))
		asMap(mutReview["properties"])["revision"] = "not-a-schema-object"
		mutWire["CoverageReview"] = mutReview

		violations := compareCoverageToolSchemas("complete_leg", completeMeta.ArgsSchema, mutWire)
		assertViolationContains(t, violations, "malformed wire property schema")
	})
}

func assertViolationContains(t *testing.T, violations []string, want string) {
	t.Helper()
	for _, v := range violations {
		if strings.Contains(v, want) {
			return
		}
	}
	t.Fatalf("expected violation containing %q, got %v", want, violations)
}
