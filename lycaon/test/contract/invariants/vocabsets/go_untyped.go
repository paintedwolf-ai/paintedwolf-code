package vocabsets

import (
	"go/ast"
	"go/constant"
	"go/types"
	"path"

	"github.com/lycaon/lycaon/test/contract/invariants"
)

// Untyped constants retain their domain through their generated declaration.
func untypedConstantOwners(r *invariants.Run, vocabs *invariants.VocabIndex) map[*types.Const]string {
	owners := map[*types.Const]string{}
	for _, v := range vocabs.All() {
		if len(v.GoConstants) == 0 {
			continue
		}
		pkg := r.TypedPackage(v.GoPackage)
		for _, file := range pkg.Files {
			if file.Rel != path.Join(v.GoPackage, v.GoFile) {
				continue
			}
			syntax := file.Syntax()
			for name, id := range v.GoConstants {
				obj, ok := pkg.Types.Scope().Lookup(name).(*types.Const)
				if !ok || obj.Pos() < syntax.Pos() || obj.Pos() > syntax.End() {
					continue
				}
				if obj.Val().Kind() == constant.String && constant.StringVal(obj.Val()) == id {
					owners[obj] = v.Name
				}
			}
		}
	}
	return owners
}

// Every key must refer to a generated constant in the same vocabulary.
func generatedKeyDomain(info *types.Info, lit *ast.CompositeLit, owners map[*types.Const]string) string {
	var domain string
	for _, entry := range lit.Elts {
		kv, ok := entry.(*ast.KeyValueExpr)
		if !ok {
			return ""
		}
		var id *ast.Ident
		switch key := ast.Unparen(kv.Key).(type) {
		case *ast.Ident:
			id = key
		case *ast.SelectorExpr:
			id = key.Sel
		default:
			return ""
		}
		obj, _ := info.Uses[id].(*types.Const)
		if owners[obj] == "" || (domain != "" && domain != owners[obj]) {
			return ""
		}
		domain = owners[obj]
	}
	return domain
}
