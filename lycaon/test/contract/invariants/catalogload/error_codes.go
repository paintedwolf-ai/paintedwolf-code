package catalogload

import (
	"go/ast"
	"go/token"

	contractcheck "github.com/lycaon/lycaon/test/contract/internal/check"
	"github.com/lycaon/lycaon/test/contract/invariants"
)

// errorCodes is where production code raises each API error code.
type errorCodes struct {
	// handlers are codes API handlers emit.
	handlers map[string]token.Pos
	// hostErrors are codes promptHostErrorCode, session host errors and
	// coded notice errors raise.
	hostErrors map[string]token.Pos
	// workerFailures are codes worker.ExecuteFailureCode maps to.
	workerFailures map[string]token.Pos
	// typed are codes other host packages hand to handlers as values.
	typed map[string]token.Pos
}

func (e *errorCodes) emitted() map[string]token.Pos {
	out := map[string]token.Pos{}
	for _, set := range []map[string]token.Pos{e.handlers, e.hostErrors, e.workerFailures, e.typed} {
		for code, pos := range set {
			out[code] = pos
		}
	}
	return out
}

// errorCodeInventory scans production Go once for raised error codes.
func errorCodeInventory(r *invariants.Run) *errorCodes {
	return invariants.FamilyPart(r.Corpus, "error code inventory", func() (*errorCodes, error) {
		apiCodes := generatedConstants(r, "pkg/api/api_error_code_ids.generated.go")
		noticeCodes := generatedConstants(r, "pkg/api/notice_codes.generated.go")
		inv := &errorCodes{handlers: map[string]token.Pos{}, hostErrors: map[string]token.Pos{}, workerFailures: map[string]token.Pos{}, typed: map[string]token.Pos{}}
		code := func(expr ast.Expr, constants map[string]string) string {
			if v, ok := invariants.LiteralString(expr); ok {
				return v
			}
			switch e := expr.(type) {
			case *ast.Ident:
				return constants[e.Name]
			case *ast.SelectorExpr:
				return constants[e.Sel.Name]
			}
			return ""
		}
		add := func(set map[string]token.Pos, expr ast.Expr, constants map[string]string) {
			v := code(expr, constants)
			if v != "" && contractcheck.IsErrorCodeShape(v) {
				set[v] = expr.Pos()
			}
		}
		for _, f := range r.GoFiles(invariants.Production, "internal/api") {
			// The generated types declare codes; a handler raises one by building its type.
			if f.Dir == "internal/api/refusal" {
				continue
			}
			ast.Inspect(f.Syntax(), func(n ast.Node) bool {
				switch node := n.(type) {
				case *ast.CompositeLit:
					if refused, ok := node.Type.(*ast.SelectorExpr); ok && invariants.SelectorName(refused) == "refusal."+refused.Sel.Name {
						if v, ok := apiCodes["ApiErrorCode"+refused.Sel.Name]; ok {
							inv.handlers[v] = refused.Pos()
						}
					}
					// View failures are resource state, not HTTP error codes.
					if invariants.TypeName(node.Type) == "SourceViewFailure" {
						return false
					}
					if invariants.TypeName(node.Type) == "SessionHostError" {
						for _, elt := range node.Elts {
							if kv, ok := elt.(*ast.KeyValueExpr); ok && invariants.SelectorName(kv.Key) == "" {
								if key, ok := kv.Key.(*ast.Ident); ok && key.Name == "Code" {
									add(inv.hostErrors, kv.Value, noticeCodes)
								}
							}
						}
					}
				case *ast.CallExpr:
					name, ok := errorEmitCallee(node.Fun)
					if !ok {
						return true
					}
					// Fail* carry the code second; the positional forms carry it third.
					at := map[string]int{"Fail": 1, "FailReason": 1, "FailDetails": 1, "Error": 2, "ErrorContext": 2, "ReasonError": 2}
					if i, ok := at[name]; ok && i < len(node.Args) {
						add(inv.handlers, node.Args[i], apiCodes)
					}
					if (name == "NewSessionHostError" && len(node.Args) == 1) || (name == "HostError" && len(node.Args) == 2) {
						add(inv.hostErrors, node.Args[0], noticeCodes)
					}
				case *ast.SelectorExpr:
					if v, ok := apiCodes[node.Sel.Name]; ok {
						inv.handlers[v] = node.Pos()
					}
				case *ast.KeyValueExpr:
					if key, ok := node.Key.(*ast.Ident); ok && key.Name == "Code" {
						add(inv.handlers, node.Value, apiCodes)
					}
				}
				return true
			})
			f.Funcs(func(fn *ast.FuncDecl) {
				if fn.Name.Name == "promptHostErrorCode" {
					returns(fn, func(v ast.Expr) { add(inv.hostErrors, v, noticeCodes) })
				}
				indexes := errorCodeResults(fn.Type.Results)
				if len(indexes) == 0 {
					return
				}
				ast.Inspect(fn.Body, func(n ast.Node) bool {
					if ret, ok := n.(*ast.ReturnStmt); ok {
						for _, i := range indexes {
							if i < len(ret.Results) {
								add(inv.handlers, ret.Results[i], apiCodes)
							}
						}
					}
					return true
				})
			})
		}
		mappers := 0
		for _, f := range r.GoFiles(invariants.Production, "internal") {
			ast.Inspect(f.Syntax(), func(n ast.Node) bool {
				switch node := n.(type) {
				case *ast.FuncDecl:
					if node.Body == nil {
						return false
					}
					switch {
					case node.Name.Name == "NoticeCode" || (node.Name.Name == "PromptFailureCode" && f.Dir == "internal/actionoutcome"):
						returns(node, func(v ast.Expr) { add(inv.hostErrors, v, noticeCodes) })
					case node.Name.Name == "ExecuteFailureCode" && node.Recv == nil && f.Dir == "internal/worker":
						mappers++
						returns(node, func(v ast.Expr) { add(inv.workerFailures, v, nil) })
					}
				case *ast.CallExpr:
					if name, ok := errorEmitCallee(node.Fun); ok && name == "NewSentinel" && len(node.Args) == 2 {
						add(inv.hostErrors, node.Args[1], noticeCodes)
					}
				case *ast.SelectorExpr:
					if v, ok := apiCodes[node.Sel.Name]; ok {
						inv.typed[v] = node.Pos()
					}
				case *ast.ValueSpec:
					if invariants.TypeName(node.Type) == "ApiErrorCode" {
						for _, value := range node.Values {
							add(inv.typed, value, nil)
						}
					}
				}
				return true
			})
		}
		if mappers != 1 {
			r.Fatalf("internal/worker declares %d ExecuteFailureCode mappers, want one", mappers)
		}
		return inv, nil
	})
}

// returns visits the single-value return results of fn.
func returns(fn *ast.FuncDecl, visit func(ast.Expr)) {
	ast.Inspect(fn.Body, func(n ast.Node) bool {
		if ret, ok := n.(*ast.ReturnStmt); ok && len(ret.Results) == 1 {
			visit(ret.Results[0])
		}
		return true
	})
}

// generatedConstants maps the string constants of a generated file.
func generatedConstants(r *invariants.Run, rel string) map[string]string {
	out := map[string]string{}
	for _, decl := range r.GoFile(rel).Syntax().Decls {
		gen, ok := decl.(*ast.GenDecl)
		if !ok || gen.Tok != token.CONST {
			continue
		}
		for _, spec := range gen.Specs {
			value := spec.(*ast.ValueSpec)
			for i, name := range value.Names {
				if i < len(value.Values) {
					if v, ok := invariants.LiteralString(value.Values[i]); ok {
						out[name.Name] = v
					}
				}
			}
		}
	}
	r.Expect(len(out), "constants in "+rel)
	return out
}

// errorCodeResults returns the result positions typed ApiErrorCode.
func errorCodeResults(results *ast.FieldList) []int {
	if results == nil {
		return nil
	}
	var indexes []int
	at := 0
	for _, field := range results.List {
		count := max(len(field.Names), 1)
		if invariants.TypeName(field.Type) == "ApiErrorCode" {
			for i := range count {
				indexes = append(indexes, at+i)
			}
		}
		at += count
	}
	return indexes
}

// errorEmitCallee names an emitting call; slog's Error and ErrorContext
// carry a log key, not a code.
func errorEmitCallee(fun ast.Expr) (string, bool) {
	switch f := fun.(type) {
	case *ast.Ident:
		return f.Name, true
	case *ast.SelectorExpr:
		if !loggerReceiver(f.X) {
			return f.Sel.Name, true
		}
	}
	return "", false
}

func loggerReceiver(x ast.Expr) bool {
	switch r := x.(type) {
	case *ast.Ident:
		return r.Name == "slog" || r.Name == "logger"
	case *ast.SelectorExpr:
		return r.Sel.Name == "Logger" || r.Sel.Name == "logger"
	case *ast.CallExpr:
		return loggerReceiver(r.Fun)
	}
	return false
}
