package errortext

import (
	"maps"
	"path"
	"strings"

	"github.com/lycaon/lycaon/test/contract/invariants"
	"github.com/odvcencio/gotreesitter"
	"github.com/paintedwolf-ai/snib"
)

var rustForbiddenMethods = map[string]bool{
	"contains":     true,
	"starts_with":  true,
	"strip_prefix": true,
	"ends_with":    true,
	"strip_suffix": true,
}

var rustErrClosureMethods = map[string]bool{
	"map_err":        true,
	"or_else":        true,
	"inspect_err":    true,
	"unwrap_or_else": true,
}

// checkRustErrorText parses production Rust files with tree-sitter and reports
// any function where error text derived from actual error-provenance bindings
// (error-typed parameters, Err(x) patterns, or map_err/or_else closure
// parameters) flows into .contains, .starts_with, .strip_prefix, .ends_with,
// .strip_suffix, ==, !=, or match within the same function.
func checkRustErrorText(r *invariants.Run) {
	checkedFiles := 0
	checkedFuncs := 0
	dirs := []string{"lycaon-den/src-tauri"}
	for _, manifest := range r.Glob("lycaon/internal/*/native/Cargo.toml") {
		dirs = append(dirs, path.Dir(manifest))
	}
	for _, dir := range dirs {
		for _, f := range r.Tree(dir, ".rs") {
			if isRustTestFile(f.Rel) || strings.HasPrefix(f.Rel, "vendor/") || strings.HasPrefix(f.Rel, "target/") {
				continue
			}
			checkedFiles++
			rel := dir + "/" + f.Rel
			src := f.Bytes()
			tree, lang, err := invariants.ParseTreeSitter("rust", src)
			if err != nil {
				r.Fatalf("parse %s: %v", rel, err)
			}
			checkedFuncs += scanRustRoot(r, rel, tree.RootNode(), lang, src)
			tree.Release()
		}
	}
	r.Expect(checkedFiles, "production Rust source files")
	r.Expect(checkedFuncs, "production Rust functions")
}

func isRustTestFile(rel string) bool {
	if strings.HasPrefix(rel, "tests/") || strings.Contains(rel, "/tests/") {
		return true
	}
	return strings.HasSuffix(rel, "_tests.rs") || strings.HasSuffix(rel, "_test.rs") || strings.HasSuffix(rel, "/tests.rs") || rel == "tests.rs"
}

func scanRustRoot(r *invariants.Run, rel string, node *gotreesitter.Node, lang *gotreesitter.Language, src []byte) int {
	if node == nil {
		return 0
	}
	count := 0
	n := node.NamedChildCount()
	skipNext := false
	for i := 0; i < n; i++ {
		child := node.NamedChild(i)
		if child == nil {
			continue
		}
		typ := child.Type(lang)
		if typ == "attribute_item" {
			text := child.Text(src)
			if strings.Contains(text, "cfg(test)") || strings.Contains(text, "#[test]") || strings.Contains(text, "::test]") {
				skipNext = true
			}
			continue
		}
		if skipNext {
			skipNext = false
			continue
		}
		switch typ {
		case "function_item":
			count++
			inspectRustFunction(r, rel, child, lang, src)
		case "impl_item", "mod_item", "trait_item", "declaration_list":
			count += scanRustRoot(r, rel, child, lang, src)
		}
	}
	return count
}

func inspectRustFunction(r *invariants.Run, rel string, fnNode *gotreesitter.Node, lang *gotreesitter.Language, src []byte) {
	nameNode := fnNode.ChildByFieldName("name", lang)
	bodyNode := fnNode.ChildByFieldName("body", lang)
	if nameNode == nil || bodyNode == nil {
		return
	}
	key := rel + ":" + nameNode.Text(src)
	errBindings := collectRustParamErrors(fnNode, lang, src)
	reported := false
	inspectRustScope(r, key, bodyNode, lang, src, errBindings, map[string]bool{}, &reported)
}

func inspectRustScope(
	r *invariants.Run,
	key string,
	scopeNode *gotreesitter.Node,
	lang *gotreesitter.Language,
	src []byte,
	parentErr map[string]bool,
	parentText map[string]bool,
	reported *bool,
) {
	errVars := maps.Clone(parentErr)
	textVars := maps.Clone(parentText)

	collectScopeErrPatterns(scopeNode, lang, src, errVars)
	propagateRustTextVars(scopeNode, lang, src, errVars, textVars)

	var walk func(node *gotreesitter.Node)
	walk = func(node *gotreesitter.Node) {
		if node == nil || *reported {
			return
		}
		typ := node.Type(lang)
		if node != scopeNode && typ == "closure_expression" {
			childErr := maps.Clone(errVars)
			if isErrClosureArg(node, lang, src) {
				if params := node.ChildByFieldName("parameters", lang); params != nil {
					addPatternIdents(params, lang, src, childErr)
				}
			}
			if body := node.ChildByFieldName("body", lang); body != nil {
				inspectRustScope(r, key, body, lang, src, childErr, textVars, reported)
			}
			return
		}
		if node != scopeNode && typ == "function_item" {
			return
		}

		switch typ {
		case "call_expression":
			fnExpr := node.ChildByFieldName("function", lang)
			if fnExpr != nil && fnExpr.Type(lang) == "field_expression" {
				field := fnExpr.ChildByFieldName("field", lang)
				recv := fnExpr.ChildByFieldName("value", lang)
				if field != nil && recv != nil && rustForbiddenMethods[field.Text(src)] && isRustErrorTextExpr(recv, lang, src, errVars, textVars) {
					reportRust(r, key, "."+field.Text(src)+"()", node, reported)
					return
				}
			}
		case "binary_expression":
			op := binaryOperator(node, src)
			if op == "==" || op == "!=" {
				left := node.ChildByFieldName("left", lang)
				right := node.ChildByFieldName("right", lang)
				if left != nil && right != nil && !isEmptyRustString(left, lang, src) && !isEmptyRustString(right, lang, src) {
					if isRustErrorTextExpr(left, lang, src, errVars, textVars) || isRustErrorTextExpr(right, lang, src, errVars, textVars) {
						reportRust(r, key, op, node, reported)
						return
					}
				}
			}
		case "match_expression":
			if val := node.ChildByFieldName("value", lang); val != nil && isRustErrorTextExpr(val, lang, src, errVars, textVars) {
				reportRust(r, key, "match", node, reported)
				return
			}
		}

		for i := 0; i < node.NamedChildCount(); i++ {
			walk(node.NamedChild(i))
		}
	}
	walk(scopeNode)
}

func reportRust(r *invariants.Run, key, detail string, node *gotreesitter.Node, reported *bool) {
	*reported = true
	rel, _, _ := strings.Cut(key, ":")
	r.ReportInput(snib.InputSite{File: rel, Line: int(node.StartPoint().Row) + 1, Key: key}, invariants.ID{Call: "check", Finding: "violation", Key: key}, "%s branches on error text via %s", key, detail)
}

func isErrClosureArg(closure *gotreesitter.Node, lang *gotreesitter.Language, src []byte) bool {
	args := closure.Parent()
	if args == nil || args.Type(lang) != "arguments" {
		return false
	}
	call := args.Parent()
	if call == nil || call.Type(lang) != "call_expression" {
		return false
	}
	fnExpr := call.ChildByFieldName("function", lang)
	if fnExpr == nil || fnExpr.Type(lang) != "field_expression" {
		return false
	}
	field := fnExpr.ChildByFieldName("field", lang)
	return field != nil && rustErrClosureMethods[field.Text(src)]
}
