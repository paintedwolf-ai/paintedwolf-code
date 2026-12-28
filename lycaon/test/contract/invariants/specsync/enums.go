package specsync

import (
	"go/constant"
	"go/types"
	"maps"
	"slices"
	"sort"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/lycaon/lycaon/internal/coordinator/loopwake"
	scancatalog "github.com/lycaon/lycaon/internal/scan/catalog"
	"github.com/lycaon/lycaon/internal/secretmatch"
	"github.com/lycaon/lycaon/internal/toolschema"
	"github.com/lycaon/lycaon/test/contract/internal/wirespec"
	"github.com/lycaon/lycaon/test/contract/invariants"
)

const (
	toolSchemasDir    = "lycaon/config/packs/painted-wolf/platform/tools/schemas"
	scannerSlotsPath  = "docs/openapi/vocab/ScanCategory.yaml"
	waitCatalog       = "lycaon/config/packs/painted-wolf/platform/tools/tool-presentation.yaml"
	waitToolSchema    = toolSchemasDir + "/wait.yaml"
	redactionSourceIn = "internal/secretmatch"
	retryReasonsIn    = "internal/llm/providerretry"
)

var enumRules = []invariants.Invariant{
	{Name: "background-termination-reasons-match-the-wire", Anchors: []invariants.Anchor{openAPI, invariants.Decl("internal/bgprocess", "TerminationReason")}, Check: backgroundTerminationReasonsMatch},
	{Name: "held-jobs-preserve-stop-reasons-across-registration", Anchors: []invariants.Anchor{openAPI, invariants.Decl("internal/tools/native/command", "ProgramSupervisor.StartJob")}, Check: heldJobsPreserveStopReasons},

	{Name: "string-enums-match-openapi-and-types", Anchors: []invariants.Anchor{openAPI, denTypes, apiPkg}, Check: stringEnumsMatch},
	{Name: "grouped-vocabularies-match-generated-go-and-den", Anchors: []invariants.Anchor{invariants.Dir("docs/openapi/vocab"), invariants.File(denVocabGroupsPath), apiPkg}, Check: groupedVocabulariesMatchGenerated},
	{Name: "redaction-sources-match-the-wire", Anchors: []invariants.Anchor{invariants.Decl(redactionSourceIn, "RedactionSource"), invariants.Decl("pkg/api", "RedactionSource")}, Check: redactionSourcesMatchTheWire},
	{Name: "secret-screen-surfaces-match-the-wire", Anchors: []invariants.Anchor{openAPI, invariants.Decl(redactionSourceIn, "ScreenSurface"), invariants.Decl("pkg/api", "ApprovalSecretSurface")}, Check: secretScreenSurfacesMatchTheWire},
	{Name: "retry-reasons-match-the-wire", Anchors: []invariants.Anchor{invariants.Decl(retryReasonsIn, "RetryReason"), invariants.Decl("pkg/api", "LLMRetryReason")}, Check: retryReasonsMatchTheWire},
	{Name: "worker-state-reasons-match-the-wire", Anchors: []invariants.Anchor{invariants.Decl("internal/workerstate", "Reason"), invariants.Decl("pkg/api", "WorkerStateReason")}, Check: workerStateReasonsMatchTheWire},
	{Name: "scanner-slots-match-go", Anchors: []invariants.Anchor{invariants.File(scannerSlotsPath), invariants.Decl("internal/scan/catalog", "SlotCategories")}, Check: scannerSlotsMatchGo},
	{Name: "wait-triggers-agree", Anchors: []invariants.Anchor{invariants.File(waitToolSchema), invariants.File(waitCatalog), invariants.Decl("internal/coordinator/loopwake", "WaitTrigger")}, Check: waitTriggersAgree},
	{Name: "verdict-coverage-matches-the-wire", Anchors: []invariants.Anchor{openAPI, invariants.File(toolSchemasDir + "/submit_verdict.yaml"), invariants.File(toolSchemasDir + "/complete_leg.yaml")}, Check: verdictCoverageMatchesTheWire},
}

// apiEnums are the string enums pkg/api declares, read once per corpus.
func apiEnums(r *invariants.Run) map[string][]string {
	return invariants.Part(r.Corpus, "pkg/api enums", func() (map[string][]string, error) {
		return wirespec.APIStringEnums(apiFiles(r)), nil
	})
}

// Every pkg/api string enum has the same values in its OpenAPI schema and
// its generated types.ts union.
func stringEnumsMatch(r *invariants.Run) {
	goEnums := apiEnums(r)
	r.Expect(len(goEnums), "pkg/api string enums")
	openAPIEnums, err := spec(r).Enums()
	must(r, "list OpenAPI enums", err)
	tsEnums := wirespec.TSEnumUnions(r.Text(denTypesPath))
	for _, name := range sortedNames(goEnums) {
		ts, ok := tsEnums[name]
		if !ok {
			r.Report("%s has no generated types.ts union", name)
		} else {
			r.Diff(name+" Go vs types.ts", goEnums[name], ts)
		}
		oapi, ok := openAPIEnums[name]
		if !ok {
			r.Report("%s has no OpenAPI enum schema", name)
		} else {
			r.Diff(name+" Go vs OpenAPI", goEnums[name], oapi)
		}
	}
}

// stringConsts returns the values of the constants of one named string type.
func stringConsts(r *invariants.Run, dir, typeName string) map[string]string {
	pkg := r.TypedPackage(dir).Types
	out := map[string]string{}
	for _, name := range pkg.Scope().Names() {
		c, ok := pkg.Scope().Lookup(name).(*types.Const)
		if !ok {
			continue
		}
		if named, ok := c.Type().(*types.Named); ok && named.Obj().Name() == typeName && c.Val().Kind() == constant.String {
			out[name] = constant.StringVal(c.Val())
		}
	}
	r.Expect(len(out), dir+" "+typeName+" constants")
	return out
}

// The wire republishes the matcher's evidence lens through a string cast, so
// each matcher value must be a wire value. The wire also carries policy,
// which no matcher detects.
func redactionSourcesMatchTheWire(r *invariants.Run) {
	wire := map[string]bool{}
	for _, value := range stringConsts(r, "pkg/api", "RedactionSource") {
		wire[value] = true
	}
	for name, value := range stringConsts(r, redactionSourceIn, "RedactionSource") {
		if !wire[value] {
			r.Report("secretmatch.%s = %q has no api.RedactionSource", name, value)
		}
	}
}

// Every OpenAPI ApprovalSecretSurface value is bound as a secretmatch.ScreenSurface
// constant and recognized by ParseScreenSurface with complete presentation facts.
func secretScreenSurfacesMatchTheWire(r *invariants.Run) {
	openAPIEnums, err := spec(r).Enums()
	must(r, "list OpenAPI enums", err)
	openAPIValues := openAPIEnums["ApprovalSecretSurface"]
	r.Expect(len(openAPIValues), "OpenAPI ApprovalSecretSurface enum")
	goSurfaces := slices.Collect(maps.Values(stringConsts(r, redactionSourceIn, "ScreenSurface")))
	r.Expect(len(goSurfaces), "secretmatch.ScreenSurface constants")
	for _, v := range checkSecretScreenSurfaces(openAPIValues, goSurfaces) {
		r.Report("%s", v.detail)
	}
}

// LLM call events republish the provider retry reason through a string cast,
// so the provider reasons and the wire values are one set: each reason is a
// wire value and each wire value has a producer.
func retryReasonsMatchTheWire(r *invariants.Run) {
	values := func(dir, typeName string) []string {
		var out []string
		for _, value := range stringConsts(r, dir, typeName) {
			out = append(out, value)
		}
		return out
	}
	r.Diff("providerretry.RetryReason vs api.LLMRetryReason",
		values(retryReasonsIn, "RetryReason"), values("pkg/api", "LLMRetryReason"))
}

// Worker roster and history projections cast internal workerstate.Reason onto
// api.WorkerStateReason; every non-empty domain reason must match the wire enum
// (which string-enums-match-openapi-and-types pins to OpenAPI and types.ts).
func workerStateReasonsMatchTheWire(r *invariants.Run) {
	var domain []string
	for _, value := range stringConsts(r, "internal/workerstate", "Reason") {
		if value != "" {
			domain = append(domain, value)
		}
	}
	var wire []string
	for _, value := range stringConsts(r, "pkg/api", "WorkerStateReason") {
		wire = append(wire, value)
	}
	r.Diff("workerstate.Reason vs api.WorkerStateReason", domain, wire)
}

type secretSurfaceViolationKind int

const (
	secretSurfaceMissingInGo secretSurfaceViolationKind = iota
	secretSurfaceMissingInOpenAPI
	secretSurfaceParserRejected
	secretSurfaceParserAcceptedUndeclared
	secretSurfaceIncompleteFacts
)

type secretSurfaceViolation struct {
	kind    secretSurfaceViolationKind
	surface string
	detail  string
}

func undeclaredSurfaceOutside(sets ...map[string]bool) string {
	candidate := "undeclared_surface"
	for {
		used := false
		for _, set := range sets {
			if set[candidate] {
				used = true
				break
			}
		}
		if !used {
			return candidate
		}
		candidate += "_x"
	}
}

func checkSecretScreenSurfaces(openAPIValues, goSurfaces []string) []secretSurfaceViolation {
	var violations []secretSurfaceViolation
	openAPISet := map[string]bool{}
	for _, value := range openAPIValues {
		openAPISet[value] = true
	}
	goSet := map[string]bool{}
	for _, value := range goSurfaces {
		goSet[value] = true
	}
	for _, value := range openAPIValues {
		if !goSet[value] {
			violations = append(violations, secretSurfaceViolation{
				kind:    secretSurfaceMissingInGo,
				surface: value,
				detail:  "OpenAPI ApprovalSecretSurface " + value + " has no secretmatch.ScreenSurface constant",
			})
		}
		surface, ok := secretmatch.ParseScreenSurface(value)
		if !ok || string(surface) != value {
			violations = append(violations, secretSurfaceViolation{
				kind:    secretSurfaceParserRejected,
				surface: value,
				detail:  "secretmatch.ParseScreenSurface(" + value + ") rejected declared OpenAPI surface",
			})
			continue
		}
		if strings.TrimSpace(surface.Label()) == "" {
			violations = append(violations, secretSurfaceViolation{
				kind:    secretSurfaceIncompleteFacts,
				surface: value,
				detail:  "secretmatch.ScreenSurface " + value + " has no declared presentation label",
			})
		}
		if dest := surface.DestinationKind(); dest == "" || !surface.AcceptsDestination(dest) {
			violations = append(violations, secretSurfaceViolation{
				kind:    secretSurfaceIncompleteFacts,
				surface: value,
				detail:  "secretmatch.ScreenSurface " + value + " has no accepted destination kind",
			})
		}
		note := strings.TrimSpace(surface.RedactionNote())
		if surface.CanRedact() != (note == "") {
			violations = append(violations, secretSurfaceViolation{
				kind:    secretSurfaceIncompleteFacts,
				surface: value,
				detail:  "secretmatch.ScreenSurface " + value + " has inconsistent redaction support",
			})
		}
	}
	for _, value := range goSurfaces {
		if !openAPISet[value] {
			violations = append(violations, secretSurfaceViolation{
				kind:    secretSurfaceMissingInOpenAPI,
				surface: value,
				detail:  "secretmatch.ScreenSurface " + value + " is missing from OpenAPI ApprovalSecretSurface",
			})
		}
	}
	for _, undeclared := range []string{"", undeclaredSurfaceOutside(openAPISet, goSet)} {
		if _, ok := secretmatch.ParseScreenSurface(undeclared); ok {
			violations = append(violations, secretSurfaceViolation{
				kind:    secretSurfaceParserAcceptedUndeclared,
				surface: undeclared,
				detail:  "secretmatch.ParseScreenSurface(" + undeclared + ") accepted undeclared surface",
			})
		}
	}
	return violations
}

// Both scanner pickers use the slot order in ScanCategory.
func scannerSlotsMatchGo(r *invariants.Run) {
	var doc groupedVocabDecl
	must(r, "decode scanner categories", yaml.Unmarshal(r.Bytes(scannerSlotsPath), &doc))
	var slots []string
	for _, value := range doc.Values {
		want := slices.Contains(value.Groups, "slot")
		if want {
			slots = append(slots, value.ID)
		}
		if scancatalog.IsSlotCategory(value.ID) != want {
			r.Report("scanner category %q slot membership differs from ScanCategory", value.ID)
		}
	}
	r.Expect(len(slots), "scanner slots")
	if got := scancatalog.SlotCategories(); !slices.Equal(got, slots) {
		r.Report("Go SlotCategories %v, declared display order %v", got, slots)
	}
}

// The wait tool's condition kinds, the host's triggers and Den's labels are
// one set; the timer is not a condition.
func waitTriggersAgree(r *invariants.Run) {
	var unit struct {
		Schema map[string]any `yaml:"schema"`
	}
	must(r, "decode "+waitToolSchema, yaml.Unmarshal(r.Bytes(waitToolSchema), &unit))
	schema := toolschema.ConditionKindEnum(unit.Schema)
	r.Expect(len(schema), "wait condition kinds")
	var host []string
	for _, trigger := range stringConsts(r, "internal/coordinator/loopwake", "WaitTrigger") {
		if trigger != string(loopwake.WaitTriggerTimer) && trigger != string(loopwake.WaitTriggerProgramDone) {
			host = append(host, trigger)
		}
	}
	r.Diff("wait condition kinds vs loopwake triggers", schema, host)
	var catalog struct {
		Conditions []struct {
			Kind string `yaml:"kind"`
		} `yaml:"wait_conditions"`
	}
	must(r, "decode "+waitCatalog, yaml.Unmarshal(r.Bytes(waitCatalog), &catalog))
	var kinds []string
	for _, row := range catalog.Conditions {
		kinds = append(kinds, row.Kind)
	}
	r.Diff("wait condition kinds vs presentation catalog", schema, kinds)
}

// The coverage member a review phase offers decodes as the wire
// CoverageReview: the same members, required set and dispositions.
func verdictCoverageMatchesTheWire(r *invariants.Run) {
	cfg, err := toolschema.LoadSchemaDir(r.Path(toolSchemasDir))
	must(r, "load tool schemas", err)
	wire := invariantDoc(r).Components.Schemas
	if schemaChild(wire["CoverageAssessment"], "disposition")["$ref"] != "#/components/schemas/CoverageDisposition" {
		r.Report("coverage assessment does not reference the disposition vocabulary")
	}
	values := stringList(wire["CoverageDisposition"]["enum"])
	r.Expect(len(values), "coverage dispositions")
	for _, name := range []string{"submit_verdict", "complete_leg"} {
		meta, ok := cfg.ToolMeta(name)
		if !ok {
			r.Fatalf("%s has no schema", name)
		}
		group := "properties"
		if name == "submit_verdict" {
			group = "$defs"
		}
		review := asMap(asMap(meta.ArgsSchema[group])["coverage_review"])
		assessment := schemaChild(schemaChild(review, "assessments"), "items")
		sameMembers(r, name+".coverage_review", review, wire["CoverageReview"])
		sameMembers(r, name+".coverage_review.assessments[]", assessment, wire["CoverageAssessment"])
		r.Diff(name+" coverage dispositions", values, stringList(schemaChild(assessment, "disposition")["enum"]))
	}
}

func sameMembers(r *invariants.Run, name string, fragment, wire map[string]any) {
	if fragment == nil || wire == nil {
		r.Report("%s: the fragment or the wire schema is missing", name)
		return
	}
	r.Diff(name+" members", sortedNames(asMap(wire["properties"])), sortedNames(asMap(fragment["properties"])))
	r.Diff(name+" required", stringList(wire["required"]), stringList(fragment["required"]))
	if fragment["additionalProperties"] != false {
		r.Report("%s must refuse undeclared members like the wire decoder", name)
	}
}

func schemaChild(schema map[string]any, name string) map[string]any {
	if name == "items" {
		return asMap(schema["items"])
	}
	return asMap(asMap(schema["properties"])[name])
}

func stringList(raw any) []string {
	var out []string
	for _, v := range asSlice(raw) {
		if s, ok := v.(string); ok {
			out = append(out, s)
		}
	}
	sort.Strings(out)
	return out
}
