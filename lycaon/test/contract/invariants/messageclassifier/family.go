// Package messageclassifier holds invariants that forbid classifier functions
// from mixing api.Message.Kind with payload pointer or slice presence checks.
package messageclassifier

import (
	"go/ast"
	"go/token"
	"go/types"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/test/contract/invariants"
)

const apiPkgPath = "github.com/lycaon/lycaon/pkg/api"

// Family is the message classifier rule table.
var Family = invariants.Family{
	Name: "message-classifier",
	Invariants: []invariants.Invariant{
		{
			Name:  "go-message-kind-and-payload-not-mixed",
			Claim: "checkGoMessageClassifiers reports any production function returning bool or a named enum/kind value that both reads api.Message.Kind and tests a pointer or slice payload field of api.Message for nil or emptiness.",
			Anchors: []invariants.Anchor{
				invariants.Decl("pkg/api", "Message"),
			},
			Exempt: goExemptions,
			Check:  checkGoMessageClassifiers,
		},
	},
}

var goExemptions = []invariants.Exemption{
	{
		Call: "check", Finding: "violation", Key: "lycaon/internal/api/workflowadmin/report_serve.go:isRenderableCompletionReport:CompletionReport,Grounding",
		Reason: "checks citation grounding presence and nil-guards CompletionReport before reading Scope on a completion report",
	},
	{
		Call: "check", Finding: "violation", Key: "lycaon/internal/session/transcript/workflow_delivery.go:Service.DeliveredWorkflowPhase:CompletionReport,Grounding",
		Reason: "checks phase metadata and evidence requirements on a declared completion report",
	},
	{
		Call: "check", Finding: "violation", Key: "lycaon/internal/workflow/topology_report.go:ReportPhaseCompletion:CompletionReport,Grounding",
		Reason: "requires grounding and validates the phase and scope of a declared completion report",
	},
}

// checkGoMessageClassifiers reports any production function returning bool or a
// named enum/kind value that both reads api.Message.Kind and tests a pointer or
// slice payload field of api.Message for nil or emptiness.
func checkGoMessageClassifiers(r *invariants.Run) {
	payloadFields := deriveMessagePayloadFields(r)
	r.Expect(len(payloadFields), "api.Message pointer or slice payload fields")

	pkgs := r.TypedPackages(invariants.Source...)
	r.Expect(len(pkgs), "typed Go source packages")
	for _, pkg := range pkgs {
		for _, f := range pkg.Files {
			if f.IsTest {
				continue
			}
			for _, decl := range f.Syntax().Decls {
				fn, ok := decl.(*ast.FuncDecl)
				if !ok || fn.Body == nil {
					continue
				}
				sig := funcDeclSignature(pkg, fn)
				inspectFunc(r, pkg, f, invariants.FuncName(fn), sig, fn.Body, payloadFields)
			}
		}
	}
}

func deriveMessagePayloadFields(r *invariants.Run) map[string]bool {
	apiPkg := r.TypedPackage("pkg/api")
	obj := apiPkg.Types.Scope().Lookup("Message")
	if obj == nil {
		r.Fatalf("pkg/api.Message is not declared")
	}
	st, ok := obj.Type().Underlying().(*types.Struct)
	if !ok {
		r.Fatalf("pkg/api.Message is not a struct")
	}
	hasKind := false
	fields := map[string]bool{}
	for i := range st.NumFields() {
		f := st.Field(i)
		if f.Name() == "Kind" {
			hasKind = true
			continue
		}
		switch f.Type().Underlying().(type) {
		case *types.Pointer, *types.Slice:
			fields[f.Name()] = true
		}
	}
	if !hasKind {
		r.Fatalf("pkg/api.Message has no Kind field")
	}
	return fields
}

func funcDeclSignature(pkg *invariants.TypedPackage, fn *ast.FuncDecl) *types.Signature {
	obj := pkg.Info.Defs[fn.Name]
	if obj == nil {
		return nil
	}
	sig, _ := obj.Type().(*types.Signature)
	return sig
}

func isClassifierSignature(sig *types.Signature) bool {
	if sig == nil {
		return false
	}
	results := sig.Results()
	if results == nil || results.Len() == 0 || results.Len() > 2 {
		return false
	}
	if results.Len() == 2 {
		second := results.At(1).Type()
		if !isBoolType(second) && !isErrorType(second) {
			return false
		}
	}
	first := results.At(0).Type()
	return isBoolType(first) || isEnumOrKindType(first)
}

func isBoolType(t types.Type) bool {
	basic, ok := t.Underlying().(*types.Basic)
	return ok && basic.Kind() == types.Bool
}

func isErrorType(t types.Type) bool {
	errType := types.Universe.Lookup("error").Type()
	return types.Identical(t, errType)
}

func isEnumOrKindType(t types.Type) bool {
	named, ok := t.(*types.Named)
	if !ok || named.Obj().Pkg() == nil {
		return false
	}
	if named.Obj().Pkg().Path() == "time" {
		return false
	}
	basic, ok := named.Underlying().(*types.Basic)
	if !ok {
		return false
	}
	switch basic.Kind() {
	case types.String, types.Int, types.Int8, types.Int16, types.Int32, types.Int64,
		types.Uint, types.Uint8, types.Uint16, types.Uint32, types.Uint64:
		return true
	default:
		return false
	}
}

func inspectFunc(
	r *invariants.Run,
	pkg *invariants.TypedPackage,
	f *invariants.GoFile,
	funcName string,
	sig *types.Signature,
	body *ast.BlockStmt,
	payloadFields map[string]bool,
) {
	// Always visit nested function literals independently.
	ast.Inspect(body, func(n ast.Node) bool {
		lit, ok := n.(*ast.FuncLit)
		if !ok || lit.Body == body {
			return true
		}
		var litSig *types.Signature
		if tv, ok := pkg.Info.Types[lit.Type]; ok {
			litSig, _ = tv.Type.(*types.Signature)
		}
		inspectFunc(r, pkg, f, funcName+"$func", litSig, lit.Body, payloadFields)
		return false
	})

	if !isClassifierSignature(sig) {
		return
	}

	readsKind := false
	testedFields := map[string]bool{}
	fieldAliases := collectPayloadAliases(pkg, body, payloadFields)

	ast.Inspect(body, func(n ast.Node) bool {
		if lit, ok := n.(*ast.FuncLit); ok && lit.Body != body {
			return false
		}
		switch node := n.(type) {
		case *ast.SelectorExpr:
			if isMessageFieldSelection(pkg, node, "Kind") {
				readsKind = true
			}
		case *ast.BinaryExpr:
			if field := payloadNilOrLenTest(pkg, node, payloadFields, fieldAliases); field != "" {
				testedFields[field] = true
			}
		}
		return true
	})

	if !readsKind || len(testedFields) == 0 {
		return
	}

	key := "lycaon/" + f.Rel + ":" + funcName
	fields := make([]string, 0, len(testedFields))
	for name := range testedFields {
		fields = append(fields, name)
	}
	slices.Sort(fields)
	// A report guard may validate its metadata without admitting other
	// payload tests such as inferring a tool step from ToolCalls.
	if r.Exempt(invariants.ID{Call: "check", Finding: "violation", Key: key + ":" + strings.Join(fields, ",")}) {
		return
	}
	r.ReportAt(body.Pos(), invariants.ID{Call: "check", Finding: "violation", Key: r.Go().Position(body.Pos())}, "%s classifies using api.Message.Kind together with payload presence (%s)", key, strings.Join(fields, ", "))
}

func collectPayloadAliases(pkg *invariants.TypedPackage, body *ast.BlockStmt, payloadFields map[string]bool) map[types.Object]string {
	aliases := map[types.Object]string{}
	ast.Inspect(body, func(n ast.Node) bool {
		if lit, ok := n.(*ast.FuncLit); ok && lit.Body != body {
			return false
		}
		switch stmt := n.(type) {
		case *ast.AssignStmt:
			if len(stmt.Lhs) != len(stmt.Rhs) {
				return true
			}
			for i, rhs := range stmt.Rhs {
				field := messagePayloadExpr(pkg, rhs, payloadFields, aliases)
				if field == "" {
					continue
				}
				if id, ok := ast.Unparen(stmt.Lhs[i]).(*ast.Ident); ok && id.Name != "_" {
					if obj := pkg.Info.Defs[id]; obj != nil {
						aliases[obj] = field
					} else if obj := pkg.Info.Uses[id]; obj != nil {
						aliases[obj] = field
					}
				}
			}
		case *ast.ValueSpec:
			if len(stmt.Names) != len(stmt.Values) {
				return true
			}
			for i, val := range stmt.Values {
				field := messagePayloadExpr(pkg, val, payloadFields, aliases)
				if field == "" {
					continue
				}
				if obj := pkg.Info.Defs[stmt.Names[i]]; obj != nil {
					aliases[obj] = field
				}
			}
		}
		return true
	})
	return aliases
}

func isPayloadComparisonOp(op token.Token) bool {
	return op == token.EQL || op == token.NEQ || op == token.GTR || op == token.LSS || op == token.GEQ || op == token.LEQ
}

func payloadNilOrLenTest(pkg *invariants.TypedPackage, bin *ast.BinaryExpr, payloadFields map[string]bool, aliases map[types.Object]string) string {
	if !isPayloadComparisonOp(bin.Op) {
		return ""
	}
	if bin.Op == token.EQL || bin.Op == token.NEQ {
		if isNilIdent(pkg, bin.Y) {
			if f := messagePayloadExpr(pkg, bin.X, payloadFields, aliases); f != "" {
				return f
			}
		}
		if isNilIdent(pkg, bin.X) {
			if f := messagePayloadExpr(pkg, bin.Y, payloadFields, aliases); f != "" {
				return f
			}
		}
	}
	if isZeroIntLit(bin.Y) {
		if f := lenOfPayloadExpr(pkg, bin.X, payloadFields, aliases); f != "" {
			return f
		}
	}
	if isZeroIntLit(bin.X) {
		if f := lenOfPayloadExpr(pkg, bin.Y, payloadFields, aliases); f != "" {
			return f
		}
	}
	return ""
}

func lenOfPayloadExpr(pkg *invariants.TypedPackage, expr ast.Expr, payloadFields map[string]bool, aliases map[types.Object]string) string {
	call, ok := ast.Unparen(expr).(*ast.CallExpr)
	if !ok || len(call.Args) != 1 {
		return ""
	}
	id, ok := ast.Unparen(call.Fun).(*ast.Ident)
	if !ok || id.Name != "len" {
		return ""
	}
	if _, ok := pkg.Info.Uses[id].(*types.Builtin); !ok {
		return ""
	}
	return messagePayloadExpr(pkg, call.Args[0], payloadFields, aliases)
}

func messagePayloadExpr(pkg *invariants.TypedPackage, expr ast.Expr, payloadFields map[string]bool, aliases map[types.Object]string) string {
	expr = ast.Unparen(expr)
	switch e := expr.(type) {
	case *ast.SelectorExpr:
		if payloadFields[e.Sel.Name] && isMessageFieldSelection(pkg, e, e.Sel.Name) {
			return e.Sel.Name
		}
	case *ast.Ident:
		if obj := pkg.Info.Uses[e]; obj != nil {
			return aliases[obj]
		}
	}
	return ""
}

func isMessageFieldSelection(pkg *invariants.TypedPackage, sel *ast.SelectorExpr, fieldName string) bool {
	if sel.Sel.Name != fieldName {
		return false
	}
	s, ok := pkg.Info.Selections[sel]
	if !ok || s.Kind() != types.FieldVal {
		return false
	}
	recv := s.Recv()
	if ptr, ok := recv.(*types.Pointer); ok {
		recv = ptr.Elem()
	}
	named, ok := recv.(*types.Named)
	return ok && named.Obj().Name() == "Message" && named.Obj().Pkg() != nil && named.Obj().Pkg().Path() == apiPkgPath
}

func isNilIdent(pkg *invariants.TypedPackage, expr ast.Expr) bool {
	id, ok := ast.Unparen(expr).(*ast.Ident)
	if !ok || id.Name != "nil" {
		return false
	}
	_, ok = pkg.Info.Uses[id].(*types.Nil)
	return ok
}

func isZeroIntLit(expr ast.Expr) bool {
	lit, ok := ast.Unparen(expr).(*ast.BasicLit)
	return ok && lit.Kind == token.INT && lit.Value == "0"
}
