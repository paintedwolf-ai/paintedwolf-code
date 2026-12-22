package forbiddencalls

import (
	"go/ast"
	"go/token"
	"path"
	"strings"

	"github.com/lycaon/lycaon/test/contract/invariants"
)

func checkInstructionWrites(r *invariants.Run) {
	const internal = "github.com/lycaon/lycaon/internal/"
	writers := []invariants.Identity{
		{Pkg: "os", Name: "WriteFile"},
		{Pkg: "os", Recv: "Root", Name: "WriteFile"},
		{Pkg: "io/ioutil", Name: "WriteFile"},
		{Pkg: internal + "approvalregistry", Name: "WriteFile"},
		{Pkg: internal + "blobcache", Name: "WriteFile"},
		{Pkg: internal + "layeredfs", Recv: "Core", Name: "WriteFile"},
	}
	for _, f := range r.GoFiles(invariants.Production, "internal") {
		r.CallsTo(f, f.Syntax(), invariants.AcceptUse("a writer value supplies no hardcoded path"), func(call *ast.CallExpr, id invariants.Identity) {
			dst := r.Argument(call, 0)
			switch id.Pkg {
			case internal + "blobcache":
				dst = r.Argument(call, 1)
			case internal + "layeredfs":
				dst = qualifiedRelativePath(dst)
			}
			if dst != nil && instructionPath(r, f, dst) {
				r.ReportKey(f.Site(call.Pos()), call.Pos(), "writes AGENTS.md outside the reviewed file-change path")
			}
		}, writers...)
	}
}

// A QualifiedPath carries its path in Rel. Runtime paths are not hardcoded.
func qualifiedRelativePath(expr ast.Expr) ast.Expr {
	lit, ok := ast.Unparen(expr).(*ast.CompositeLit)
	if !ok {
		return nil
	}
	for i, elt := range lit.Elts {
		if kv, ok := elt.(*ast.KeyValueExpr); ok {
			if field, ok := kv.Key.(*ast.Ident); ok && field.Name == "Rel" {
				return kv.Value
			}
		} else if i == 1 {
			return elt
		}
	}
	return nil
}

func instructionPath(r *invariants.Run, f *invariants.GoFile, expr ast.Expr) bool {
	dynamic := invariants.AcceptUse("only a statically fixed destination name is a hardcoded write")
	if value, status := r.StringValue(f, expr, dynamic); status == invariants.StringConstant {
		return path.Base(strings.ReplaceAll(value, "\\", "/")) == "AGENTS.md"
	}
	switch e := ast.Unparen(expr).(type) {
	case *ast.BinaryExpr:
		if e.Op == token.ADD {
			suffix, status := r.StringValue(f, e.Y, dynamic)
			return status == invariants.StringConstant && strings.HasSuffix(strings.ReplaceAll(suffix, "\\", "/"), "/AGENTS.md")
		}
	case *ast.CallExpr:
		if len(e.Args) == 0 || e.Ellipsis.IsValid() {
			return false
		}
		id := r.ResolveCall(f, e).Object
		if id.Is("path/filepath", "Join") || id.Is("path", "Join") {
			return instructionPath(r, f, r.Argument(e, len(e.Args)-1))
		}
	}
	return false
}
