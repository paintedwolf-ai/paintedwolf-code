package specsync

import (
	"go/constant"
	"go/token"
	"go/types"
	"regexp"
	"slices"
	"strings"

	"github.com/paintedwolf-ai/snib"

	"github.com/lycaon/lycaon/internal/coordinator/loopwake"
	scancatalog "github.com/lycaon/lycaon/internal/scan/catalog"
	"github.com/lycaon/lycaon/internal/toolschema"
	"github.com/lycaon/lycaon/test/contract/internal/wirespec"
	"github.com/lycaon/lycaon/test/contract/invariants"
)

const (
	toolSchemasDir    = "lycaon/config/packs/painted-wolf/platform/tools/schemas"
	scannerSlotsPath  = "lycaon-den/src/settings/extensions/scanners-catalog-model.ts"
	waitLabelsPath    = "lycaon-den/src/chat/session/thinking-activity-label.ts"
	waitToolSchema    = toolSchemasDir + "/wait.yaml"
	redactionSourceIn = "internal/secretmatch"
)

var enumRules = []invariants.Invariant{
	{Name: "background-termination-reasons-match-the-wire", Claim: "Termination constants and wire values must agree.", Anchors: []invariants.Anchor{openAPI, invariants.Decl("internal/bgprocess", "TerminationReason")}, Check: backgroundTerminationReasonsMatch},
	{Name: "held-jobs-preserve-stop-reasons-across-registration", Claim: "Held jobs preserve their stop reason across registration so callers receive the original cause.", Anchors: []invariants.Anchor{openAPI, invariants.Decl("internal/tools/native/command", "ProgramSupervisor.StartJob")}, Check: heldJobsPreserveStopReasons},

	{Name: "string-enums-match-openapi-and-types", Claim: "Published enums have matching Go, OpenAPI and TypeScript members.", Anchors: []invariants.Anchor{openAPI, denTypes, apiPkg}, Check: stringEnumsMatch},
	{Name: "redaction-sources-match-the-wire", Claim: "Internal redaction sources have wire values.", Anchors: []invariants.Anchor{invariants.Decl(redactionSourceIn, "RedactionSource"), invariants.Decl("pkg/api", "RedactionSource")}, Check: redactionSourcesMatchTheWire},
	{Name: "scanner-slots-match-go", Claim: "Scanner labels and order match Go declarations.", Anchors: []invariants.Anchor{invariants.File(scannerSlotsPath)}, Check: scannerSlotsMatchGo},
	{Name: "wait-triggers-agree", Claim: "Wait kinds agree across the schema, triggers and Den labels.", Anchors: []invariants.Anchor{invariants.File(waitToolSchema), invariants.File(waitLabelsPath)}, Check: waitTriggersAgree},
	{Name: "verdict-coverage-matches-the-wire", Claim: "Verdict coverage properties and required sets agree with the wire.", Anchors: []invariants.Anchor{openAPI, invariants.File(toolSchemasDir + "/submit_verdict.yaml")}, Check: verdictCoverageMatchesTheWire},
}

func wireSchemas(r *invariants.Run) invariants.Document {
	return invariants.YAML(r, openAPIPath).Child(r, "components", "schemas")
}

// Every pkg/api string enum has the same values in its OpenAPI schema and
// its generated types.ts union.
func stringEnumsMatch(r *invariants.Run) {
	goEnums := make(map[string][]snib.Item)
	wirespec.VisitAPIStringEnums(apiFiles(r), func(name, value string, pos token.Pos) {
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
			r.Report("%s has no generated types.ts union", name)
		} else {
			r.Agree(goSide, snib.Side{Name: name + " types.ts", Items: ts})
		}
		_, ok = openAPIEnums[name]
		if !ok {
			r.Report("%s has no OpenAPI enum schema", name)
		} else {
			r.Agree(goSide, snib.Side{Name: name + " OpenAPI", Items: schemas.Child(r, name, "enum").Items(r)})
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

var scannerSlotsTS = regexp.MustCompile(`export const SCANNER_SLOTS = \[([^\]]*)\] as const;`)

// Den lists the scanner slots itself so empty slots keep their display order;
// the list and its order follow Go.
func scannerSlotsMatchGo(r *invariants.Run) {
	match := scannerSlotsTS.FindStringSubmatch(r.Text(scannerSlotsPath))
	if match == nil {
		r.Fatalf("SCANNER_SLOTS not found in %s", scannerSlotsPath)
	}
	var den []string
	for _, part := range strings.Split(match[1], ",") {
		if part = strings.Trim(strings.TrimSpace(part), `"`); part != "" {
			den = append(den, part)
		}
	}
	if goSlots := scancatalog.SlotCategories(); !slices.Equal(den, goSlots) {
		r.Report("Den SCANNER_SLOTS %v, Go SlotCategories %v; the order is display order", den, goSlots)
	}
}

var waitLabelsTS = regexp.MustCompile(`(?s)WAIT_CONDITION_LABELS[^=]*=\s*\{(.*?)\n\};`)

// The wait tool's condition kinds, the host's triggers and Den's labels are
// one set; the timer is not a condition.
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
	r.Agree(schema, snib.Side{Name: "loopwake triggers", Items: host})
	text := r.Text(waitLabelsPath)
	block := waitLabelsTS.FindStringSubmatchIndex(text)
	if block == nil {
		r.Fatalf("WAIT_CONDITION_LABELS not found in %s", waitLabelsPath)
	}
	var den []snib.Item
	for _, m := range regexp.MustCompile(`(?m)^\s*([a-z_]+):`).FindAllStringSubmatchIndex(text[block[2]:block[3]], -1) {
		key := text[block[2]+m[2] : block[2]+m[3]]
		if key != "timer" {
			den = append(den, snib.InputItem(invariants.TextSite(waitLabelsPath, text, block[2]+m[2], key)))
		}
	}
	r.Agree(schema, snib.Side{Name: "Den labels", Items: den})
}

// The coverage member a review phase offers decodes as the wire
// CoverageReview: the same members, required set and dispositions.
func verdictCoverageMatchesTheWire(r *invariants.Run) {
	cfg, err := toolschema.LoadSchemaDir(r.Path(toolSchemasDir))
	must(r, "load tool schemas", err)
	if _, ok := cfg.ToolMeta("submit_verdict"); !ok {
		r.Fatalf("submit_verdict has no schema")
	}
	review := invariants.YAML(r, toolSchemasDir+"/submit_verdict.yaml").Child(r, "schema", "$defs", "coverage_review")
	assessment := review.Child(r, "properties", "assessments", "items")
	wire := wireSchemas(r)
	wireAssessment := wire.Child(r, "CoverageAssessment")
	sameMembers(r, "coverage_review", review, wire.Child(r, "CoverageReview"))
	sameMembers(r, "coverage_review.assessments[]", assessment, wireAssessment)
	r.Agree(
		snib.Side{Name: "wire dispositions", Items: wireAssessment.Child(r, "properties", "disposition", "enum").Items(r)},
		snib.Side{Name: "coverage dispositions", Items: assessment.Child(r, "properties", "disposition", "enum").Items(r)},
	)
}

func sameMembers(r *invariants.Run, name string, fragment, wire invariants.Document) {
	r.Agree(
		snib.Side{Name: "wire members", Items: wire.Child(r, "properties").Keys(r)},
		snib.Side{Name: name + " members", Items: fragment.Child(r, "properties").Keys(r)},
	)
	r.Agree(
		snib.Side{Name: "wire required", Items: wire.Child(r, "required").Items(r)},
		snib.Side{Name: name + " required", Items: fragment.Child(r, "required").Items(r)},
	)
	allow := fragment.Child(r, "additionalProperties")
	if allow.Node.Tag != "!!bool" || allow.Node.Value != "false" {
		r.ReportInput(snib.InputSite{File: allow.File, Line: allow.Node.Line, Key: name}, "%s must refuse undeclared members like the wire decoder", name)
	}
}
