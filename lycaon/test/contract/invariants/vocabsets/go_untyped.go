package vocabsets

import (
	"go/ast"
	"go/constant"
	"go/types"

	"github.com/lycaon/lycaon/test/contract/invariants"
)

// Untyped constants retain their domain through their generated declaration.
func untypedConstantOwners(r *invariants.Run, vocabs *invariants.VocabIndex) map[*types.Const]string {
	owners := map[*types.Const]string{}
	for _, v := range vocabs.All() {
		if !v.GoUntyped {
			continue
		}
		pkg := r.TypedPackage(v.GoPackage)
		for _, file := range pkg.Syntax() {
			if !ast.IsGenerated(file) || !declaresVocabulary(file, v.Source) {
				continue
			}
			scope := pkg.Types.Scope()
			for _, name := range scope.Names() {
				obj, ok := scope.Lookup(name).(*types.Const)
				if !ok || obj.Pos() < file.Pos() || obj.Pos() > file.End() {
					continue
				}
				if obj.Val().Kind() == constant.String && v.Values[constant.StringVal(obj.Val())] {
					owners[obj] = v.Name
				}
			}
		}
	}
	return owners
}

func declaresVocabulary(file *ast.File, source string) bool {
	for _, group := range file.Comments {
		if group.Pos() > file.Package {
			break
		}
		for _, comment := range group.List {
			if comment.Text == "// Source: "+source {
				return true
			}
		}
	}
	return false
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
