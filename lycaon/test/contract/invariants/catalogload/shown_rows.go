package catalogload

import (
	"go/ast"
	"go/constant"
	"go/types"
	"reflect"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/paintedwolf-ai/snib"

	"github.com/lycaon/lycaon/test/contract/invariants"
)

const (
	recordRelationsYAML = "lycaon/config/packs/painted-wolf/platform/tools/record-relations.yaml"
	wireDir             = "pkg/api"
)

// The rule reads that the host sets the fact, not that it does so for the row.
// What the chat draws from it is checked in record-rows-in-the-chat.test.ts.
var shownRows = []invariants.Invariant{{
	Name:  "chat-shows-record-rows-from-facts-the-host-states",
	Claim: "Each fact that the relation catalog names for showing a written row is one the host puts on a call's result or on a message.",
	Anchors: []invariants.Anchor{
		invariants.File(recordRelationsYAML),
		invariants.Decl(wireDir, "ToolResult"),
		invariants.Decl(wireDir, "Message"),
	},
	Check: checkShownRows,
}}

func checkShownRows(r *invariants.Run) {
	fields := resultFields(r)
	results, kinds := statedFacts(r)
	shown := 0
	relations := invariants.YAML(r, recordRelationsYAML).Child(r, "relations")
	for i := 1; i < len(relations.Node.Content); i += 2 {
		for _, operation := range children(child(child(relations.Node.Content[i], "write"), "operations")) {
			id, chat := child(operation, "id"), child(operation, "chat")
			result, message := child(chat, "result"), child(chat, "message")
			var node *yaml.Node
			stated := false
			switch {
			case result != nil:
				node, stated = result, results[fields[result.Value]]
			case message != nil:
				node, stated = message, kinds[message.Value]
			default:
				continue
			}
			shown++
			if !stated {
				site := snib.InputSite{File: recordRelationsYAML, Key: id.Value, Line: node.Line}
				r.ReportInput(site, invariants.ID{Call: "check", Finding: "violation", Key: id.Value},
					"%s: the chat shows its row from %q, which the host never states", id.Value, node.Value)
			}
		}
	}
	r.Expect(shown, "record rows that the chat shows from a fact")
}

func child(node *yaml.Node, key string) *yaml.Node {
	if node == nil || node.Kind != yaml.MappingNode {
		return nil
	}
	for i := 0; i+1 < len(node.Content); i += 2 {
		if node.Content[i].Value == key {
			return node.Content[i+1]
		}
	}
	return nil
}

func children(node *yaml.Node) []*yaml.Node {
	if node == nil {
		return nil
	}
	return node.Content
}

// resultFields maps each name of a tool result on the wire to its Go field.
func resultFields(r *invariants.Run) map[string]string {
	out := map[string]string{}
	object, ok := r.TypedPackage(wireDir).Types.Scope().Lookup("ToolResult").(*types.TypeName)
	if !ok {
		r.Fatalf("%s.ToolResult is not a type", wireDir)
	}
	fields, ok := object.Type().Underlying().(*types.Struct)
	if !ok {
		r.Fatalf("%s.ToolResult is not a struct", wireDir)
	}
	for i := range fields.NumFields() {
		name, _, _ := strings.Cut(reflect.StructTag(fields.Tag(i)).Get("json"), ",")
		out[name] = fields.Field(i).Name()
	}
	return out
}

// statedFacts reads which fields of a tool result the host sets, and with which
// constant kinds it makes messages.
func statedFacts(r *invariants.Run) (results, kinds map[string]bool) {
	results, kinds = map[string]bool{}, map[string]bool{}
	for _, pkg := range r.TypedPackages("internal") {
		set := func(owner types.Type, field string, value ast.Expr) {
			switch wireType(owner) {
			case "ToolResult":
				results[field] = true
			case "Message":
				if tv := pkg.Info.Types[value]; field == "Kind" && tv.Value != nil && tv.Value.Kind() == constant.String {
					kinds[constant.StringVal(tv.Value)] = true
				}
			}
		}
		for _, f := range pkg.Files {
			ast.Inspect(f.Syntax(), func(n ast.Node) bool {
				switch n := n.(type) {
				case *ast.AssignStmt:
					for i, target := range n.Lhs {
						if sel, ok := target.(*ast.SelectorExpr); ok && len(n.Lhs) == len(n.Rhs) {
							set(pkg.Info.TypeOf(sel.X), sel.Sel.Name, n.Rhs[i])
						}
					}
				case *ast.CompositeLit:
					for _, element := range n.Elts {
						if pair, ok := element.(*ast.KeyValueExpr); ok {
							if key, ok := pair.Key.(*ast.Ident); ok {
								set(pkg.Info.TypeOf(n), key.Name, pair.Value)
							}
						}
					}
				}
				return true
			})
		}
	}
	return results, kinds
}

// wireType names the wire type t is or points to.
func wireType(t types.Type) string {
	if t == nil {
		return ""
	}
	if pointer, ok := types.Unalias(t).(*types.Pointer); ok {
		t = pointer.Elem()
	}
	named, ok := types.Unalias(t).(*types.Named)
	if !ok || named.Obj().Pkg() == nil || !strings.HasSuffix(named.Obj().Pkg().Path(), "/"+wireDir) {
		return ""
	}
	return named.Obj().Name()
}
