package vocabsets

import (
	"fmt"
	"strings"

	"github.com/lycaon/lycaon/test/contract/invariants"
	"github.com/odvcencio/gotreesitter"
)

// pyPolicyBindings tracks verified imports of vocab_catalog and
// require_live_policy_codes within one Python module, while fail-closed
// rejecting any shadowed or non-stock binding.
type pyPolicyBindings struct {
	directAliases map[string]bool
	moduleAliases map[string]bool
	shadowed      map[string]bool
}

func scanPyPolicyBindings(root *gotreesitter.Node, lang *gotreesitter.Language, src []byte) pyPolicyBindings {
	b := pyPolicyBindings{
		directAliases: map[string]bool{},
		moduleAliases: map[string]bool{},
		shadowed:      map[string]bool{},
	}
	var walk func(n *gotreesitter.Node)
	walk = func(n *gotreesitter.Node) {
		if n == nil {
			return
		}
		switch n.Type(lang) {
		case "import_statement":
			for i := 0; i < n.NamedChildCount(); i++ {
				child := n.NamedChild(i)
				switch child.Type(lang) {
				case "dotted_name":
					name := child.Text(src)
					if name == "vocab_catalog" {
						b.moduleAliases["vocab_catalog"] = true
					} else {
						top, _, _ := strings.Cut(name, ".")
						b.shadowed[top] = true
					}
				case "aliased_import":
					orig := child.ChildByFieldName("name", lang)
					alias := child.ChildByFieldName("alias", lang)
					if orig != nil && alias != nil {
						if orig.Text(src) == "vocab_catalog" {
							b.moduleAliases[alias.Text(src)] = true
						} else {
							b.shadowed[alias.Text(src)] = true
						}
					}
				}
			}
			return
		case "import_from_statement":
			mod := n.ChildByFieldName("module_name", lang)
			isStock := mod != nil && mod.Type(lang) == "dotted_name" && mod.Text(src) == "vocab_catalog"
			for i := 0; i < n.NamedChildCount(); i++ {
				child := n.NamedChild(i)
				if mod != nil && child.StartByte() == mod.StartByte() {
					continue
				}
				switch child.Type(lang) {
				case "dotted_name":
					name := child.Text(src)
					if isStock && name == "require_live_policy_codes" {
						b.directAliases["require_live_policy_codes"] = true
					} else {
						b.shadowed[name] = true
					}
				case "aliased_import":
					orig := child.ChildByFieldName("name", lang)
					alias := child.ChildByFieldName("alias", lang)
					if orig != nil && alias != nil {
						if isStock && orig.Text(src) == "require_live_policy_codes" {
							b.directAliases[alias.Text(src)] = true
						} else {
							b.shadowed[alias.Text(src)] = true
						}
					}
				case "wildcard_import":
					b.shadowed["require_live_policy_codes"] = true
					b.shadowed["vocab_catalog"] = true
				}
			}
			return
		case "function_definition", "class_definition":
			if name := n.ChildByFieldName("name", lang); name != nil {
				b.shadowed[name.Text(src)] = true
			}
			if params := n.ChildByFieldName("parameters", lang); params != nil {
				markPyTargetNames(params, lang, src, b.shadowed)
			}
		case "assignment", "augmented_assignment":
			if left := n.ChildByFieldName("left", lang); left != nil {
				markPyTargetNames(left, lang, src, b.shadowed)
			}
		case "named_expression":
			if name := n.ChildByFieldName("name", lang); name != nil {
				markPyTargetNames(name, lang, src, b.shadowed)
			}
		case "for_statement":
			if left := n.ChildByFieldName("left", lang); left != nil {
				markPyTargetNames(left, lang, src, b.shadowed)
			}
		case "as_pattern_target":
			markPyTargetNames(n, lang, src, b.shadowed)
		case "except_clause":
			for i := 0; i < n.NamedChildCount(); i++ {
				c := n.NamedChild(i)
				if c.Type(lang) == "as_pattern" {
					if alias := c.ChildByFieldName("alias", lang); alias != nil {
						markPyTargetNames(alias, lang, src, b.shadowed)
					}
				}
			}
		}
		for i := 0; i < n.NamedChildCount(); i++ {
			walk(n.NamedChild(i))
		}
	}
	walk(root)
	return b
}

func markPyTargetNames(n *gotreesitter.Node, lang *gotreesitter.Language, src []byte, out map[string]bool) {
	if n == nil {
		return
	}
	switch n.Type(lang) {
	case "identifier":
		out[n.Text(src)] = true
		return
	case "attribute":
		// Mutating mod.require_live_policy_codes = ... invalidates mod.
		if obj := n.ChildByFieldName("object", lang); obj != nil && obj.Type(lang) == "identifier" {
			out[obj.Text(src)] = true
		}
		return
	}
	for i := 0; i < n.NamedChildCount(); i++ {
		markPyTargetNames(n.NamedChild(i), lang, src, out)
	}
}

func (b pyPolicyBindings) isValidDirect(name string) bool {
	return b.directAliases[name] && !b.shadowed[name]
}

func (b pyPolicyBindings) isValidModule(name string) bool {
	return b.moduleAliases[name] && !b.shadowed[name]
}

// isStockLivePolicyCodeValidation reports whether node (a Python tuple/list/set
// literal, optionally wrapped in a single unshadowed frozenset(...) call) is
// passed as the sole positional argument — with no keyword or splat arguments
// that could substitute catalog paths — to a verified, unshadowed
// vocab_catalog.require_live_policy_codes binding.
func isStockLivePolicyCodeValidation(node *gotreesitter.Node, lang *gotreesitter.Language, src []byte, bindings pyPolicyBindings) bool {
	arg := node
	parent := arg.Parent()
	if parent == nil {
		return false
	}
	// Unwrap optional single-arg frozenset(node) wrapper if frozenset is not shadowed.
	if parent.Type(lang) == "argument_list" && parent.NamedChildCount() == 1 {
		if outer := parent.Parent(); outer != nil && outer.Type(lang) == "call" {
			if fn := outer.ChildByFieldName("function", lang); fn != nil && fn.Type(lang) == "identifier" && fn.Text(src) == "frozenset" && !bindings.shadowed["frozenset"] {
				arg = outer
				parent = arg.Parent()
				if parent == nil {
					return false
				}
			}
		}
	}
	if parent.Type(lang) != "argument_list" || parent.NamedChildCount() != 1 || parent.NamedChild(0).StartByte() != arg.StartByte() {
		return false
	}
	call := parent.Parent()
	if call == nil || call.Type(lang) != "call" {
		return false
	}
	fn := call.ChildByFieldName("function", lang)
	if fn == nil {
		return false
	}
	switch fn.Type(lang) {
	case "identifier":
		return bindings.isValidDirect(fn.Text(src))
	case "attribute":
		obj := fn.ChildByFieldName("object", lang)
		attr := fn.ChildByFieldName("attribute", lang)
		return obj != nil && attr != nil &&
			obj.Type(lang) == "identifier" &&
			bindings.isValidModule(obj.Text(src)) &&
			attr.Text(src) == "require_live_policy_codes"
	}
	return false
}

// checkPythonPolicyCodeValidations verifies every Python literal set wrapped
// in a stock vocab_catalog.require_live_policy_codes call against the single
// corpus-loaded live policy-codes vocabulary, reporting retired or undeclared
// codes and marking valid live-code sets so they are not flagged as unvalidated copies.
func checkPythonPolicyCodeValidations(r *invariants.Run, vocabs *invariants.VocabIndex, sets []LiteralSet) []setIssue {
	policyCodes, ok := vocabs.ByName("policy-codes")
	if !ok {
		r.Fatalf("missing policy-codes vocabulary")
	}
	var issues []setIssue
	for i := range sets {
		s := &sets[i]
		if !s.ValidatedPolicyCodes {
			continue
		}
		valid := true
		for _, m := range s.Members {
			if policyCodes.Retired[m] {
				issues = append(issues, setIssue{s.site(s.File + ":" + m), fmt.Sprintf("require_live_policy_codes contains retired policy code %q", m)})
				valid = false
			} else if !policyCodes.Values[m] {
				issues = append(issues, setIssue{s.site(s.File + ":" + m), fmt.Sprintf("require_live_policy_codes contains undeclared policy code %q", m)})
				valid = false
			}
		}
		if valid {
			s.NonSet = "stock live policy code validation"
		}
	}
	return issues
}
