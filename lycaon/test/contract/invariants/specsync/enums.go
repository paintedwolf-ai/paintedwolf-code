package specsync

import (
	"go/constant"
	"go/token"
	"go/types"
	"maps"
	"slices"
	"strings"

	"github.com/paintedwolf-ai/snib"

	"gopkg.in/yaml.v3"

	"github.com/lycaon/lycaon/internal/coordinator/loopwake"
	scancatalog "github.com/lycaon/lycaon/internal/scan/catalog"
	"github.com/lycaon/lycaon/internal/secretmatch"
	"github.com/lycaon/lycaon/internal/toolschema"
	"github.com/lycaon/lycaon/internal/workflow/verdictcall"
	"github.com/lycaon/lycaon/test/contract/internal/wirespec"
	"github.com/lycaon/lycaon/test/contract/invariants"
)

const (
	toolSchemasDir    = "lycaon/config/packs/painted-wolf/platform/tools/schemas"
	scannerSlotsPath  = "docs/openapi/vocab/ScanCategory.yaml"
	waitCatalog       = "lycaon/config/packs/painted-wolf/platform/tools/tool-presentation.yaml"
	deliverySchemas   = "lycaon/config/packs/painted-wolf/platform/tools/operation-schemas"
	verdictMembers    = "lycaon/config/packs/painted-wolf/platform/host/verdict-members.yaml"
	waitToolSchema    = toolSchemasDir + "/wait.yaml"
	redactionSourceIn = "internal/secretmatch"
	retryReasonsIn    = "internal/llm/providerretry"
)

var enumRules = []invariants.Invariant{
	{Name: "background-termination-reasons-match-the-wire", Claim: "Termination constants and wire values must agree.", Anchors: []invariants.Anchor{openAPI, invariants.Decl("internal/bgprocess", "TerminationReason")}, Check: backgroundTerminationReasonsMatch},

	{Name: "string-enums-match-openapi-and-types", Claim: "Published enums have matching Go, OpenAPI and TypeScript members.", Anchors: []invariants.Anchor{openAPI, denTypes, apiPkg}, Check: stringEnumsMatch},
	{Name: "grouped-vocabularies-match-generated-go-and-den", Claim: "Generated Go and Den group helpers carry exactly the declared membership, and production code selects a group through them.", Anchors: []invariants.Anchor{invariants.Dir("docs/openapi/vocab"), invariants.File(denVocabGroupsPath), apiPkg}, Check: groupedVocabulariesMatchGenerated},
	{Name: "redaction-sources-match-the-wire", Claim: "Internal redaction sources have wire values.", Anchors: []invariants.Anchor{invariants.Decl(redactionSourceIn, "RedactionSource"), invariants.Decl("pkg/api", "RedactionSource")}, Check: redactionSourcesMatchTheWire},
	{Name: "secret-screen-surfaces-match-the-wire", Claim: "Each approval secret surface on the wire is parsed by the screen and has complete presentation facts.", Anchors: []invariants.Anchor{openAPI, invariants.Decl(redactionSourceIn, "ScreenSurface"), invariants.Decl("pkg/api", "ApprovalSecretSurface")}, Check: secretScreenSurfacesMatchTheWire},
	{Name: "retry-reasons-match-the-wire", Claim: "Provider retry reasons reach the wire through a cast, so both sides declare the same set.", Anchors: []invariants.Anchor{invariants.Decl(retryReasonsIn, "RetryReason"), invariants.Decl("pkg/api", "LLMRetryReason")}, Check: retryReasonsMatchTheWire},
	{Name: "worker-state-reasons-match-the-wire", Claim: "Internal worker state reasons match wire WorkerStateReason values.", Anchors: []invariants.Anchor{invariants.Decl("internal/workerstate", "Reason"), invariants.Decl("pkg/api", "WorkerStateReason")}, Check: workerStateReasonsMatchTheWire},
	{Name: "scanner-slots-match-go", Claim: "Scanner slots keep the declared membership and display order in Go.", Anchors: []invariants.Anchor{invariants.File(scannerSlotsPath), invariants.Decl("internal/scan/catalog", "SlotCategories")}, Check: scannerSlotsMatchGo},
	{Name: "wait-triggers-agree", Claim: "Wait kinds agree across the tool schema, host triggers and presentation catalog.", Anchors: []invariants.Anchor{invariants.File(waitToolSchema), invariants.File(waitCatalog), invariants.Decl("internal/coordinator/loopwake", "WaitTrigger")}, Check: waitTriggersAgree},
	{Name: "verdict-coverage-matches-the-wire", Claim: "Verdict coverage properties and required sets agree with the wire.", Anchors: []invariants.Anchor{openAPI, invariants.File(verdictMembers), invariants.File(deliverySchemas + "/" + deliverySchema + ".yaml")}, Check: verdictCoverageMatchesTheWire},
}

func wireSchemas(r *invariants.Run) invariants.Document {
	return invariants.YAML(r, openAPIPath).Child(r, "components", "schemas")
}

// Every pkg/api string enum has the same values in its OpenAPI schema and
// its generated types.ts union.
func stringEnumsMatch(r *invariants.Run) {
	goEnums := make(map[string][]snib.Item)
	wirespec.VisitAPIStringEnums(r.TypedPackage("pkg/api").Types, func(name, value string, pos token.Pos) {
		goEnums[name] = append(goEnums[name], snib.GoItem(value, pos))
	})
	r.Expect(len(goEnums), "pkg/api string enums")
	openAPIEnums, err := spec(r).Enums()
	must(r, "list OpenAPI enums", err)
	types := r.Text(denTypesPath)
	tsEnums := wirespec.TSEnumUnions(types, func(key string, offset int) snib.Item {
		return snib.InputItem(invariants.TextSite(denTypesPath, types, offset, key))
	})
	schemas := wireSchemas(r)
	for _, name := range sortedNames(goEnums) {
		goSide := snib.Side{Name: name + " Go", Items: goEnums[name]}
		ts, ok := tsEnums[name]
		if !ok {
			r.ReportAt(r.Declaration("pkg/api", name).Pos, invariants.ID{Call: "check", Finding: "violation", Key: name}, "%s has no generated types.ts union", name)
		} else {
			r.ExactCoverage(callIdent("enum_ts", name), goSide, snib.Side{Name: name + " types.ts", Items: ts})
		}
		_, ok = openAPIEnums[name]
		if !ok {
			r.ReportAt(r.Declaration("pkg/api", name).Pos, invariants.ID{Call: "check", Finding: "violation", Key: name}, "%s has no OpenAPI enum schema", name)
		} else {
			r.ExactCoverage(callIdent("enum_openapi", name), goSide, snib.Side{Name: name + " OpenAPI", Items: schemas.Child(r, name, "enum").Items(r)})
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
			r.ReportAt(r.Declaration(redactionSourceIn, name).Pos, invariants.ID{Call: "check", Finding: "violation", Key: name}, "secretmatch.%s = %q has no api.RedactionSource", name, value)
		}
	}
}

// Every OpenAPI ApprovalSecretSurface value is bound as a secretmatch.ScreenSurface
// constant and recognized by ParseScreenSurface with complete presentation facts.
func secretScreenSurfacesMatchTheWire(r *invariants.Run) {
	sites := map[string]snib.InputSite{}
	var openAPIValues []string
	enum := wireSchemas(r).Child(r, "ApprovalSecretSurface", "enum")
	for _, value := range enum.Node.Content {
		openAPIValues = append(openAPIValues, value.Value)
		sites[value.Value] = snib.InputSite{File: enum.File, Line: value.Line, Key: value.Value}
	}
	r.Expect(len(openAPIValues), "OpenAPI ApprovalSecretSurface enum")
	names := map[string]string{}
	for name, value := range stringConsts(r, redactionSourceIn, "ScreenSurface") {
		names[value] = name
	}
	for _, v := range checkSecretScreenSurfaces(openAPIValues, slices.Sorted(maps.Keys(names))) {
		switch v.kind {
		case secretSurfaceMissingInOpenAPI:
			r.ReportAt(r.Declaration(redactionSourceIn, names[v.surface]).Pos, invariants.ID{Call: "check", Finding: "violation", Key: v.surface}, "%s", v.detail)
		case secretSurfaceParserAcceptedUndeclared:
			r.ReportAt(r.Declaration(redactionSourceIn, "ScreenSurface").Pos, invariants.ID{Call: "check", Finding: "violation", Key: "undeclared"}, "%s", v.detail)
		default:
			r.ReportInput(sites[v.surface], invariants.ID{Call: "check", Finding:

			// LLM call events republish the provider retry reason through a string cast,
			// so the provider reasons and the wire values are one set: each reason is a
			// wire value and each wire value has a producer.
			"violation", Key: sites[v.surface].Key}, "%s", v.detail)
		}
	}
}

func retryReasonsMatchTheWire(r *invariants.Run) {
	side := func(dir, typeName string) snib.Side {
		side := snib.Side{Name: dir + " " + typeName}
		for name, value := range stringConsts(r, dir, typeName) {
			side.Items = append(side.Items, snib.GoItem(value, r.Declaration(dir, name).Pos))
		}
		return side
	}
	r.ExactCoverage("agree_3", side(retryReasonsIn, "RetryReason"), side("pkg/api", "LLMRetryReason"))
}

// Worker roster and history projections cast internal workerstate.Reason onto
// api.WorkerStateReason; every non-empty domain reason must match the wire enum
// (which string-enums-match-openapi-and-types pins to OpenAPI and types.ts).
func workerStateReasonsMatchTheWire(r *invariants.Run) {
	domain := snib.Side{Name: "internal/workerstate Reason"}
	for name, value := range stringConsts(r, "internal/workerstate", "Reason") {
		if value != "" {
			domain.Items = append(domain.Items, snib.GoItem(value, r.Declaration("internal/workerstate", name).Pos))
		}
	}
	wire := snib.Side{Name: "pkg/api WorkerStateReason"}
	for name, value := range stringConsts(r, "pkg/api", "WorkerStateReason") {
		wire.Items = append(wire.Items, snib.GoItem(value, r.Declaration("pkg/api", name).Pos))
	}
	r.ExactCoverage("worker_state_reasons", domain, wire)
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
	slotSide := snib.Side{Name: "declared scanner slots"}
	for _, value := range doc.Values {
		site := snib.InputSite{File: scannerSlotsPath, Line: value.line, Key: value.ID}
		want := slices.Contains(value.Groups, "slot")
		if want {
			slots = append(slots, value.ID)
			slotSide.Items = append(slotSide.Items, snib.InputItem(site))
		}
		if scancatalog.IsSlotCategory(value.ID) != want {
			r.ReportInput(site, invariants.ID{Call: "check", Finding: "violation", Key: site.Key}, "scanner category %q slot membership differs from ScanCategory", value.ID)
		}
	}
	pos := r.Declaration("internal/scan/catalog", "SlotCategories").Pos
	got := scancatalog.SlotCategories()
	r.ExactCoverage("agree_4", slotSide, invariants.SetAt("Go SlotCategories", pos, got))
	if sameSet(got, slots) && !slices.Equal(got, slots) {
		r.ReportAt(pos, invariants.ID{Call: "check", Finding: "violation", Key: "SlotCategories"}, "Go SlotCategories %v, declared display order %v", got, slots)
	}
}

// sameSet reports equal members in any order.
func sameSet(a, b []string) bool {
	return slices.Equal(slices.Sorted(slices.Values(a)), slices.Sorted(slices.Values(b)))
}

// The wait tool's condition kinds, the host's triggers and the presentation
// catalog are one set; the timer is not a condition.
func waitTriggersAgree(r *invariants.Run) {
	const dir = "internal/coordinator/loopwake"
	kinds := invariants.YAML(r, waitToolSchema).Child(r, "schema", "properties", "conditions", "items", "properties", "kind", "enum")
	schema := snib.Side{Name: "wait condition kinds", Items: kinds.Items(r)}
	var host []snib.Item
	for name, trigger := range stringConsts(r, dir, "WaitTrigger") {
		if trigger != string(loopwake.WaitTriggerTimer) && trigger != string(loopwake.WaitTriggerProgramDone) {
			host = append(host, snib.GoItem(trigger, r.Declaration(dir, name).Pos))
		}
	}
	r.ExactCoverage("agree_5", schema, snib.Side{Name: "loopwake triggers", Items: host})
	var labels []snib.Item
	catalog := invariants.YAML(r, waitCatalog).Child(r, "wait_conditions")
	for _, row := range catalog.Node.Content {
		kind := invariants.Document{File: waitCatalog, Node: row}.Child(r, "kind").Node
		labels = append(labels, snib.InputItem(snib.InputSite{File: waitCatalog, Line: kind.Line, Key: kind.Value}))
	}
	r.ExactCoverage("agree_6", schema, snib.Side{Name: "presentation catalog", Items: labels})
}

// The coverage member a review phase offers decodes as the wire
// CoverageReview: the same members, required set, field shapes and dispositions.
func verdictCoverageMatchesTheWire(r *invariants.Run) {
	cfg, err := toolschema.LoadSchemaDir(r.Path(deliverySchemas))
	must(r, "load operation schemas", err)
	wire := wireSchemas(r)
	wireAssessment := wire.Child(r, "CoverageAssessment")
	if ref := wireAssessment.Child(r, "properties", "disposition", "$ref").Node; ref.Value != "#/components/schemas/CoverageDisposition" {
		r.ReportInput(snib.InputSite{File: openAPIPath, Line: ref.Line, Key: "CoverageAssessment.disposition"}, invariants.ID{Call: "check", Finding: "violation", Key: "CoverageAssessment.disposition"}, "coverage assessment does not reference the disposition vocabulary")
	}
	dispositions := snib.Side{Name: "wire dispositions", Items: wire.Child(r, "CoverageDisposition", "enum").Items(r)}
	var wireMap map[string]any
	must(r, "decode wire schemas", wire.Node.Decode(&wireMap))
	meta, ok := cfg.ToolMeta(deliverySchema)
	if !ok {
		r.Fatalf("%s has no schema", deliverySchema)
	}
	var members verdictcall.Catalog
	must(r, "decode verdict members", invariants.YAML(r, verdictMembers).Node.Decode(&members))
	verdictReview, err := composedCoverageReview(members)
	must(r, "compose a verdict with coverage", err)
	deliveryFile := deliverySchemas + "/" + deliverySchema + ".yaml"
	for _, source := range []struct {
		name, file string
		declared   invariants.Document
		schema     map[string]any
	}{
		{verdictColumn, verdictMembers, invariants.YAML(r, verdictMembers).Child(r, "members", "coverage_review"), verdictReview},
		{deliverySchema, deliveryFile, invariants.YAML(r, deliveryFile).Child(r, "schema", "properties", "coverage_review"), schemaChild(meta.ArgsSchema, "coverage_review")},
	} {
		key := source.name + ".coverage_review"
		assessment := source.declared.Child(r, "properties", "assessments", "items")
		sameMembers(r, key, source.declared, wire.Child(r, "CoverageReview"))
		sameMembers(r, key+".assessments[]", assessment, wireAssessment)
		r.ExactCoverage(callIdent("tool_coverage_dispositions", source.name), dispositions, snib.Side{Name: source.name + " coverage dispositions", Items: assessment.Child(r, "properties", "disposition", "enum").Items(r)})
		for _, violation := range compareCoverageSchemas(source.name, source.schema, wireMap) {
			r.ReportInput(snib.InputSite{File: source.file, Line: source.declared.Node.Line, Key: key}, invariants.ID{Call: "check", Finding: "violation", Key: key}, "%s", violation)
		}
	}
}

func schemaChild(schema map[string]any, name string) map[string]any {
	if name == "items" {
		return asMap(schema["items"])
	}
	return asMap(asMap(schema["properties"])[name])
}

func sameMembers(r *invariants.Run, name string, fragment, wire invariants.Document) {
	r.ExactCoverage(callIdent("wire_members", name), snib.Side{Name: "wire members", Items: wire.Child(r, "properties").Keys(r)},
		snib.Side{Name: name + " members", Items: fragment.Child(r, "properties").Keys(r)},
	)
	r.ExactCoverage(callIdent("wire_required", name), snib.Side{Name: "wire required", Items: wire.Child(r, "required").Items(r)},
		snib.Side{Name: name + " required", Items: fragment.Child(r, "required").Items(r)},
	)
	allow := fragment.Child(r, "additionalProperties")
	if allow.Node.Tag != "!!bool" || allow.Node.Value != "false" {
		r.ReportInput(snib.InputSite{File: allow.File, Line: allow.Node.Line, Key: name}, invariants.ID{Call: "check", Finding: "violation", Key: name}, "%s must refuse undeclared members like the wire decoder", name)
	}
}
