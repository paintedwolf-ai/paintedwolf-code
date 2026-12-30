package specsync

import (
	"go/ast"
	"strings"

	"github.com/lycaon/lycaon/test/contract/internal/wirespec"
	"github.com/lycaon/lycaon/test/contract/invariants"
)

var structRules = []invariants.Invariant{
	{Name: "wire-structs-match-openapi-and-types", Claim: "Go, OpenAPI and TypeScript wire objects agree.", Anchors: []invariants.Anchor{openAPI, denTypes, apiPkg}, Check: wireStructsMatch},
	{Name: "tagged-structs-reach-the-wire", Claim: "Tagged structs are reachable through the published schema.", Anchors: []invariants.Anchor{openAPI, denTypes, apiPkg}, Check: taggedStructsReachTheWire},
	{Name: "untagged-structs-are-accounted", Claim: "Untagged structs require a declared classification.", Anchors: []invariants.Anchor{apiPkg}, Check: untaggedStructsAccounted},
	{Name: "embedded-structs-are-accounted", Claim: "Embedded fields require explicit representation or a declared exception.", Anchors: []invariants.Anchor{apiPkg}, Check: embeddedStructsAccounted},
	{Name: "struct-exemptions-are-live", Claim: "Each struct exception has a live subject and a reason.", Anchors: []invariants.Anchor{apiPkg}, Check: structExemptionsLive},
	{Name: "openapi-objects-have-go-types", Claim: "Object schemas have Go types or documented exceptions.", Anchors: []invariants.Anchor{openAPI, denTypes, apiPkg}, Exempt: objectsWithoutGoTypes, Check: objectsHaveGoTypes},
	{Name: "exported-wire-fields-have-json-tags", Claim: "Exported wire fields carry JSON tags.", Anchors: []invariants.Anchor{apiPkg}, Check: exportedFieldsHaveJSONTags},
	{Name: "json-tags-are-snake-case", Claim: "Wire JSON keys use snake case.", Anchors: []invariants.Anchor{apiPkg}, Check: jsonTagsAreSnakeCase},
	{Name: "message-request-assembly-off-wire", Claim: "Request assembly is transient frame state, so neither Go JSON nor OpenAPI exposes it.", Anchors: []invariants.Anchor{openAPI, invariants.Decl("pkg/api", "Message")}, Check: messageRequestAssemblyOffWire},
}

// objectsWithoutGoTypes are object schemas no pkg/api struct carries.
var objectsWithoutGoTypes = []invariants.Exemption{
	{Call: "check", Finding: "violation", Key: "ToolApprovalApproveBody", Reason: "a checkpoint resolve variant; it lands in the flat ResolveCheckpointRequest"},
	{Call: "check", Finding: "violation", Key: "ToolApprovalRejectBody", Reason: "a checkpoint resolve variant; it lands in the flat ResolveCheckpointRequest"},
	{Call: "check", Finding: "violation", Key: "ContentApplyResolveBody", Reason: "a checkpoint resolve variant; it lands in the flat ResolveCheckpointRequest"},
	{Call: "check", Finding: "violation", Key: "SummarizeAnchor", Reason: "summarize tool output"},
	{Call: "check", Finding: "violation", Key: "SummarizeNextAction", Reason: "summarize tool output"},
	{Call: "check", Finding: "violation", Key: "SummarizeResponse", Reason: "summarize tool output"},
	{Call: "check", Finding: "violation", Key: "SummarizePack", Reason: "summarize tool output"},
}

// structScan is the struct view of pkg/api, read once per corpus.
func structScan(r *invariants.Run) wirespec.APIStructScan {
	return invariants.Part(r.Corpus, "pkg/api structs", func() (wirespec.APIStructScan, error) {
		return wirespec.ScanAPIStructs(apiFiles(r)), nil
	})
}

func structCatalog(r *invariants.Run) wirespec.StructCatalogResult {
	return invariants.Part(r.Corpus, "wire struct catalog", func() (wirespec.StructCatalogResult, error) {
		return wirespec.StructCatalog(structScan(r), spec(r), r.Text(denTypesPath))
	})
}

// Each tagged pkg/api struct has the same fields, with the same optionality,
// in its OpenAPI schema and its generated types.ts schema.
func wireStructsMatch(r *invariants.Run) {
	catalog := structCatalog(r)
	r.Expect(len(catalog.Specs), "wire structs in pkg/api")
	denTypesText := r.Text(denTypesPath)
	sDoc := spec(r)
	for _, s := range catalog.Specs {
		if err := wirespec.SyncWireStructFields(sDoc, denTypesText, s); err != nil {
			r.ReportAt(r.Declaration("pkg/api", s.GoName).Pos, invariants.ID{Call: "check", Finding:

			// A tagged pkg/api struct reaches both projections or is declared Go-internal
			// or a union carrier.
			"violation", Key: s.GoName}, "%v", err)
		}
	}
}

func taggedStructsReachTheWire(r *invariants.Run) {
	for _, gap := range structCatalog(r).Gaps {
		r.ReportAt(r.Declaration("pkg/api", gap.GoName).Pos, invariants.ID{Call: "check", Finding: "violation", Key: gap.GoName}, "%s: %s; publish its schema and regenerate, or declare it in StructGoInternal or StructOneOfCarrier", gap.GoName, gap.Reason())
	}
}

// A struct without JSON tags would marshal PascalCase field names.
func untaggedStructsAccounted(r *invariants.Run) {
	for _, name := range structScan(r).Untagged {
		if !wirespec.StructExempt(name) {
			r.ReportAt(r.Declaration("pkg/api", name).Pos, invariants.ID{Call: "check", Finding: "violation", Key: name}, "%s: exported pkg/api struct with no JSON-tagged field", name)
		}
	}
}

// The flat scan cannot see promoted fields, so an embedding struct's shape
// would come out short.
func embeddedStructsAccounted(r *invariants.Run) {
	for _, name := range structScan(r).Embedded {
		if !wirespec.StructExempt(name) {
			r.ReportAt(r.Declaration("pkg/api", name).Pos, invariants.ID{Call: "check", Finding: "violation", Key: name}, "%s: embeds a field; spell the promoted fields out with JSON tags", name)
		}
	}
}

// An exemption names a live struct, gives a reason, and sits in one map.
func structExemptionsLive(r *invariants.Run) {
	scan := structScan(r)
	live := map[string]bool{}
	for name := range scan.Tagged {
		live[name] = true
	}
	for _, names := range [][]string{scan.Untagged, scan.Empty} {
		for _, name := range names {
			live[name] = true
		}
	}
	seen := map[string]bool{}
	for _, list := range []string{"StructGoInternal", "StructOneOfCarrier"} {
		decl := r.Declaration("test/contract/internal/wirespec", list)
		spec, ok := decl.Node.(*ast.ValueSpec)
		if !ok || len(spec.Values) != 1 {
			r.Fatalf("%s must be a map declaration", list)
		}
		values, ok := spec.Values[0].(*ast.CompositeLit)
		if !ok {
			r.Fatalf("%s must list each exemption", list)
		}
		for _, item := range values.Elts {
			entry, ok := item.(*ast.KeyValueExpr)
			if !ok {
				r.Fatalf("%s needs a name and a reason per exemption", list)
			}
			name, named := invariants.LiteralString(entry.Key)
			reason, explained := invariants.LiteralString(entry.Value)
			if !named || !explained {
				r.Fatalf("%s needs literal names and reasons", list)
			}
			switch {
			case !live[name]:
				r.ReportAt(entry.Pos(), invariants.ID{Call: "check", Finding: "violation", Key: name}, "%s: exempted, but pkg/api has no such exported struct", name)
			case strings.TrimSpace(reason) == "":
				r.ReportAt(entry.Pos(), invariants.ID{Call: "check", Finding: "violation", Key: name}, "%s: exempted without a reason", name)
			case seen[name]:
				r.ReportAt(entry.Pos(), invariants.ID{Call: "check", Finding: "violation", Key: name}, "%s: declared both Go-internal and a union carrier", name)
			}
			seen[name] = true
		}
	}
}

func objectsHaveGoTypes(r *invariants.Run) {
	objects, err := spec(r).ObjectSchemas()
	must(r, "list object schemas", err)
	carried := map[string]bool{}
	for _, s := range structCatalog(r).Specs {
		carried[s.OpenAPISchema] = true
	}
	for _, name := range sortedNames(objects) {
		if !carried[name] {
			r.ReportInput(wireSite(r, name, "components", "schemas", name), invariants.ID{Call: "check", Finding: "violation", Key: wireSite(r, name, "components", "schemas", name).Key}, "object schema %s has no Go wire type", name)
		}
	}
}

// structFields visits each named field of each struct type in pkg/api.
func structFields(r *invariants.Run, visit func(f *invariants.GoFile, typeName string, field *ast.Field, json string)) {
	for _, f := range r.GoFiles(invariants.Production, "pkg/api") {
		ast.Inspect(f.Syntax(), func(n ast.Node) bool {
			ts, ok := n.(*ast.TypeSpec)
			if !ok {
				return true
			}
			st, ok := ts.Type.(*ast.StructType)
			if !ok || st.Fields == nil {
				return true
			}
			for _, field := range st.Fields.List {
				if len(field.Names) == 0 {
					continue // an embedded field marshals through its own type
				}
				tag := ""
				if field.Tag != nil {
					tag = strings.Trim(field.Tag.Value, "`")
				}
				visit(f, ts.Name.Name, field, jsonTag(tag))
			}
			return true
		})
	}
}

// jsonTag is the value of the json key of a struct tag, or "".
func jsonTag(tag string) string {
	_, rest, ok := strings.Cut(tag, `json:"`)
	if !ok {
		return ""
	}
	value, _, _ := strings.Cut(rest, `"`)
	return value
}

// An exported field without a JSON tag would serialize under its Go name.
func exportedFieldsHaveJSONTags(r *invariants.Run) {
	structFields(r, func(f *invariants.GoFile, typeName string, field *ast.Field, json string) {
		for _, name := range field.Names {
			if name.IsExported() && json == "" {
				r.ReportAt(name.Pos(), invariants.ID{Call: "check", Finding: "violation", Key: typeName + "." + name.Name}, "%s.%s has no json tag", typeName, name.Name)
			}
		}
	})
}

func jsonTagsAreSnakeCase(r *invariants.Run) {
	structFields(r, func(f *invariants.GoFile, typeName string, field *ast.Field, json string) {
		key, _, _ := strings.Cut(json, ",")
		if key != "" && key != "-" && !rxSnakeCase.MatchString(key) {
			r.ReportAt(field.Pos(), invariants.ID{Call: "check", Finding: "violation", Key: typeName + "." + field.Names[0].Name}, "%s.%s has json key %q, which is not snake_case", typeName, field.Names[0].Name, key)
		}
	})
}

func messageRequestAssemblyOffWire(r *invariants.Run) {
	found := false
	structFields(r, func(_ *invariants.GoFile, typeName string, field *ast.Field, json string) {
		if typeName != "Message" {
			return
		}
		for _, name := range field.Names {
			if name.Name == "RequestAssembly" {
				found = true
				if json != "-" {
					r.ReportAt(name.Pos(), invariants.ID{Call: "check", Finding: "violation", Key: "Message.RequestAssembly"}, `Message.RequestAssembly has json tag %q; transient frame state must use json:"-"`, json)
				}
			}
		}
	})
	if !found {
		r.ReportAt(r.Declaration("pkg/api", "Message").Pos, invariants.ID{Call: "check", Finding: "violation", Key: "Message"}, "Message has no RequestAssembly field")
	}
	props, err := spec(r).SchemaProperties("Message")
	must(r, "read OpenAPI Message properties", err)
	r.Expect(len(props), "OpenAPI Message properties")
	for _, prop := range props {
		if prop == "request_assembly" {
			r.ReportInput(wireSite(r, "Message.request_assembly", "components", "schemas", "Message", "properties", prop), invariants.ID{Call: "check", Finding: "violation", Key: wireSite(r, "Message.request_assembly", "components", "schemas", "Message", "properties", prop).Key}, "OpenAPI Message schema exposes request_assembly; transient frame state must stay off the wire")
		}
	}
}
