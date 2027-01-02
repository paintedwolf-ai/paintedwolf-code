package forbiddencalls

import (
	"go/ast"
	"go/types"

	"github.com/lycaon/lycaon/test/contract/invariants"
)

var recordedNames = []struct {
	dir, name string
	fields    []string
}{
	{"internal/layeredfs", "QualifiedPath", []string{"Rel"}},
	{"internal/worker", "promoteMutation", []string{"path"}},
	{"internal/repochange", "WorktreeChange", []string{"Path"}},
	{"internal/coordinationrecords", "OverlayPathEntry", []string{"Path"}},
	{"internal/sandbox", "SurveyEntry", []string{"Rel"}},
	{"internal/sourcecatalog", "Entry", []string{"Path", "Parent"}},
	{"internal/sourcefeed", "Change", []string{"Path", "FromPath"}},
	{"internal/sourceledger", "RecordLocation", []string{"Path", "FromPath"}},
	{"internal/sourceledger", "TrackInput", []string{"Path"}},
	{"internal/sourceledger", "HeldEdit", []string{"Path"}},
	{"internal/editordoc", "PathRef", []string{"Path"}},
	{"internal/editordoc", "PromotedDocumentSync", []string{"Path"}},
}

func recordedNameAnchors() []invariants.Anchor {
	var anchors []invariants.Anchor
	for _, entry := range recordedNames {
		for _, field := range entry.fields {
			anchors = append(anchors, invariants.Decl(entry.dir, entry.name+"."+field))
		}
	}
	return anchors
}

var workerPaths = []invariants.Invariant{{
	Name:    "worker-paths-keep-their-spelling",
	Claim:   "Recorded paths keep their exact spelling because trimming a name can select a different file.",
	Anchors: recordedNameAnchors(),
	Check: func(r *invariants.Run) {
		fields := make(map[types.Object]bool)
		for _, entry := range recordedNames {
			pkg := r.TypedPackage(entry.dir).Types
			decl := pkg.Scope().Lookup(entry.name)
			if decl == nil {
				r.Fatalf("cannot resolve %s.%s", entry.dir, entry.name)
				return
			}
			for _, member := range entry.fields {
				field, _, _ := types.LookupFieldOrMethod(decl.Type(), false, pkg, member)
				if field == nil {
					r.Fatalf("cannot resolve %s.%s", entry.name, member)
					return
				}
				fields[field] = true
			}
		}
		trims := []invariants.Identity{{Pkg: "github.com/lycaon/lycaon/pkg/pathglob", Name: "NormalizeRel"}}
		for _, name := range []string{"TrimSpace", "Trim", "TrimLeft", "TrimRight", "TrimFunc", "TrimLeftFunc", "TrimRightFunc"} {
			trims = append(trims, invariants.Identity{Pkg: "strings", Name: name})
		}
		for _, group := range r.TypedPackages(invariants.Source...) {
			syntax := group.Syntax()
			for i, file := range group.Files {
				copiedField := map[types.Object]string{}
				fieldOf := func(expr ast.Expr) (string, bool) {
					switch e := ast.Unparen(expr).(type) {
					case *ast.SelectorExpr:
						if fields[group.Info.Uses[e.Sel]] {
							return e.Sel.Name, true
						}
					case *ast.Ident:
						if name, ok := copiedField[group.Info.ObjectOf(e)]; ok {
							return name, true
						}
					}
					return "", false
				}
				// Track local copies of recorded path fields (e.g. p := plan.path; TrimSpace(p)).
				for changed := true; changed; {
					changed = false
					ast.Inspect(syntax[i], func(n ast.Node) bool {
						switch node := n.(type) {
						case *ast.AssignStmt:
							for j, rhs := range node.Rhs {
								if j < len(node.Lhs) {
									if name, ok := fieldOf(rhs); ok {
										if id, ok := ast.Unparen(node.Lhs[j]).(*ast.Ident); ok {
											if obj := group.Info.ObjectOf(id); obj != nil && copiedField[obj] == "" {
												copiedField[obj] = name
												changed = true
											}
										}
									}
								}
							}
						case *ast.ValueSpec:
							for j, rhs := range node.Values {
								if j < len(node.Names) {
									if name, ok := fieldOf(rhs); ok {
										if obj := group.Info.ObjectOf(node.Names[j]); obj != nil && copiedField[obj] == "" {
											copiedField[obj] = name
											changed = true
										}
									}
								}
							}
						}
						return true
					})
				}
				r.RefsTo(file, syntax[i], func(ref invariants.Reference) {
					if ref.Use != invariants.RefCall {
						return
					}
					call := ref.Node.(*ast.CallExpr)
					if len(call.Args) == 0 {
						return
					}
					if name, ok := fieldOf(call.Args[0]); ok {
						r.ReportAt(call.Args[0].Pos(), invariants.ID{Call: "check", Finding: "violation", Key: file.Site(call.Args[0].Pos()) + ":" + name}, "trimming a recorded name can select a different file")
					}
				}, trims...)
			}
		}
	},
}}
