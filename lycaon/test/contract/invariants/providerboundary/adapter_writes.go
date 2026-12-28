package providerboundary

import (
	"go/ast"
	"go/token"
	"go/types"
	"strings"
	"unicode"

	"github.com/lycaon/lycaon/test/contract/invariants"
)

var loopPackagePrefixes = []string{
	"internal/coordinator/promptloop",
	"internal/coordinator/assembly",
	"internal/coordinator/surface",
	"internal/session/turnexecution",
	"internal/session/execution",
	"internal/session/loading",
	"internal/session/promptsource",
	"internal/oar",
	"internal/guidance",
}

var forbiddenAdapterFieldExact = map[string]bool{
	"tier":          true,
	"modeltier":     true,
	"providertier":  true,
	"family":        true,
	"modelfamily":   true,
	"modelclass":    true,
	"modelsize":     true,
	"paramsize":     true,
	"parametersize": true,
	"sizeclass":     true,
	"locality":      true,
	"islocal":       true,
	"localmodel":    true,
	"localprovider": true,
}

func checkAdapterWritesToLoopStructs(r *invariants.Run) {
	prog := r.Types()
	loopStructs := collectLoopReadStructs(r, prog)
	r.Expect(len(loopStructs), "structs referenced by loop packages")

	adapterPkgs := 0
	for _, pkgPath := range prog.Order {
		pkg := prog.Packages[pkgPath]
		if pkg == nil || len(pkg.Files) == 0 || !invariants.Under(pkg.Files[0], adapterPkgPrefix) {
			continue
		}
		adapterPkgs++
		for i, f := range pkg.Files {
			if f.IsTest {
				continue
			}
			inspectAdapterFileWrites(r, pkg.Info, f, pkg.Syntax()[i], loopStructs)
		}
	}
	r.Expect(adapterPkgs, "provider adapter packages below "+adapterPkgPrefix)
}

func collectLoopReadStructs(r *invariants.Run, prog *invariants.Program) map[*types.TypeName]bool {
	loopPkgs := 0
	structs := map[*types.TypeName]bool{}
	for _, pkgPath := range prog.Order {
		pkg := prog.Packages[pkgPath]
		if pkg == nil || len(pkg.Files) == 0 || !invariants.Under(pkg.Files[0], loopPackagePrefixes...) {
			continue
		}
		loopPkgs++
		for _, sel := range pkg.Info.Selections {
			recordStructType(sel.Recv(), structs)
			recordStructType(sel.Type(), structs)
		}
		for _, obj := range pkg.Info.Uses {
			if obj != nil {
				recordStructType(obj.Type(), structs)
			}
		}
	}
	r.Expect(loopPkgs, "loop packages")
	return structs
}

func recordStructType(t types.Type, out map[*types.TypeName]bool) {
	if t == nil {
		return
	}
	for {
		switch u := t.(type) {
		case *types.Pointer:
			t = u.Elem()
		case *types.Slice:
			t = u.Elem()
		case *types.Array:
			t = u.Elem()
		default:
			goto done
		}
	}
done:
	named, ok := t.(*types.Named)
	if !ok {
		return
	}
	if _, isStruct := named.Underlying().(*types.Struct); isStruct {
		out[named.Obj()] = true
	}
}

func inspectAdapterFileWrites(r *invariants.Run, info *types.Info, f *invariants.GoFile, file *ast.File, loopStructs map[*types.TypeName]bool) {
	ast.Inspect(file, func(n ast.Node) bool {
		switch node := n.(type) {
		case *ast.CompositeLit:
			tn := unwrapStructTypeName(info.TypeOf(node))
			if tn == nil || !loopStructs[tn] {
				return true
			}
			for _, elt := range node.Elts {
				kv, ok := elt.(*ast.KeyValueExpr)
				if !ok {
					continue
				}
				field, ok := kv.Key.(*ast.Ident)
				if ok && isForbiddenAdapterField(field.Name) {
					reportAdapterWrite(r, f, kv.Pos(), tn, field.Name)
				}
			}
		case *ast.AssignStmt:
			for _, lhs := range node.Lhs {
				sel, ok := ast.Unparen(lhs).(*ast.SelectorExpr)
				if !ok || !isForbiddenAdapterField(sel.Sel.Name) {
					continue
				}
				tn := unwrapStructTypeName(info.TypeOf(sel.X))
				if tn != nil && loopStructs[tn] {
					reportAdapterWrite(r, f, sel.Pos(), tn, sel.Sel.Name)
				}
			}
		}
		return true
	})
}

func reportAdapterWrite(r *invariants.Run, f *invariants.GoFile, pos token.Pos, tn *types.TypeName, field string) {
	if r.Exempt(invariants.ID{Call: "check", Finding: "violation", Key: f.Site(pos)}) {
		return
	}
	r.ReportAt(pos, invariants.ID{Call: "check", Finding: "violation", Key: r.Go().Position(pos)}, "adapter writes %s.%s into loop-read struct", tn.Name(), field)
}

func unwrapStructTypeName(t types.Type) *types.TypeName {
	if t == nil {
		return nil
	}
	for {
		ptr, ok := t.(*types.Pointer)
		if !ok {
			break
		}
		t = ptr.Elem()
	}
	named, ok := t.(*types.Named)
	if !ok {
		return nil
	}
	if _, isStruct := named.Underlying().(*types.Struct); !isStruct {
		return nil
	}
	return named.Obj()
}

func isForbiddenAdapterField(name string) bool {
	lower := strings.ToLower(name)
	if forbiddenAdapterFieldExact[lower] {
		return true
	}
	tokens := splitCamelTokens(name)
	for i, tok := range tokens {
		switch tok {
		case "tier", "family", "locality":
			return true
		case "size":
			if i > 0 && (tokens[i-1] == "model" || tokens[i-1] == "param" || tokens[i-1] == "parameter") {
				return true
			}
		case "local":
			if i == 0 || tokens[i-1] == "is" || tokens[i-1] == "provider" || tokens[i-1] == "model" {
				return true
			}
		}
	}
	return false
}

func splitCamelTokens(s string) []string {
	var tokens []string
	start := 0
	runes := []rune(s)
	for i := 1; i < len(runes); i++ {
		if unicode.IsUpper(runes[i]) && (unicode.IsLower(runes[i-1]) || (i+1 < len(runes) && unicode.IsLower(runes[i+1]))) {
			tokens = append(tokens, strings.ToLower(string(runes[start:i])))
			start = i
		}
	}
	if start < len(runes) {
		tokens = append(tokens, strings.ToLower(string(runes[start:])))
	}
	return tokens
}
