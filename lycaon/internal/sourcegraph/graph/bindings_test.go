package graph

import (
	"context"
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/odvcencio/gotreesitter"
	"github.com/odvcencio/gotreesitter/grammars"
)

// nonBindingNodes lists grammar nodes whose names contain a binding-related
// word (such as var, let, val, assign, for, catch, pattern, field, property)
// that do not introduce a local or member value binding shadowing bare calls.
var nonBindingNodes = map[string]string{
	"apex": `assignment_operator field_access field_list for_clause for_statement for_type java_field_access
		local_variable_declaration using_lookup_bind_clause using_lookup_bind_expression`,
	"bash": `c_style_for_statement extglob_pattern for_statement special_variable_name variable_assignment
		variable_assignments`,
	"c": `abstract_array_declarator abstract_function_declarator abstract_parenthesized_declarator
		abstract_pointer_declarator enumerator enumerator_list field_declaration field_declaration_list
		field_designator for_statement seh_except_clause subscript_range_designator`,
	"c_sharp": `and_pattern catch_filter_clause constant_pattern element_binding_expression for_statement
		local_declaration_statement local_function_statement member_binding_expression negated_pattern
		positional_pattern_clause property_pattern_clause range_expression relational_pattern`,
	"cairo": `base_field_initializer const_parameter field_declaration field_declaration_list field_initializer
		field_initializer_list range_expression range_pattern shorthand_field_initializer tuple_enum_pattern`,
	"circom":     `for_statement`,
	"clojure":    `sym_val_lit var_quoting_lit`,
	"commonlisp": `for_clause for_clause_word var_quoting_lit`,
	"cpp": `abstract_array_declarator abstract_function_declarator abstract_parenthesized_declarator
		abstract_pointer_declarator abstract_reference_declarator enumerator enumerator_list
		field_declaration_list field_designator field_initializer field_initializer_list for_statement
		lambda_declarator new_declarator pointer_type_declarator seh_except_clause subscript_range_designator`,
	"dart": `assignment_expression_without_cascade const_builtin const_object_expression constant_pattern field_initializer for_element for_statement
		local_function_declaration local_variable_declaration record_field record_type_field
		record_type_named_field`,
	"elixir": `catch_block rescue_block`,
	"go":     `const_declaration field_declaration field_declaration_list field_name_list for_clause for_statement var_declaration var_spec_list`,
	"groovy": `for_loop`,
	"hack": `const_declaration const_declarator context_const_declaration enumerator field_initializer field_specifier for_statement
		foreach_statement pipe_variable property_declaration property_declarator type_const_declaration
		typed_enumerator variable`,
	"java":       `catch_type field_access for_statement local_variable_declaration record_pattern_body`,
	"javascript": `computed_property_name field_definition for_statement meta_property private_property_identifier regex_pattern shorthand_property_identifier`,
	"jsonnet":    `field local local_bind`,
	"julia":      `for_clause for_statement let_statement range_expression`,
	"kotlin":     `binding_pattern_kind property_delegate property_modifier range_expression range_test`,
	"lua":        `field for_statement implicit_variable_declaration`,
	"move": `field_declaration field_initializer positional_pattern quantifier_binding range_expression
		spec_apply_pattern spec_let spec_property spec_variable`,
	"ocaml": `assign_operator class_binding class_type_binding field_declaration field_get_expression field_name
		field_path instance_variable_definition instance_variable_expression instance_variable_name
		instance_variable_specification let_and_operator let_class_expression let_expression
		let_open_class_expression let_open_class_type let_operator local_open_expression local_open_type
		module_binding range_pattern type_binding type_variable`,
	"perl": `assignment_expression container_variable cstyle_for_statement for_statement keyval_container_variable
		postfix_for_expression slice_container_variable`,
	"php": `assignment_expression augmented_assignment_expression const_declaration const_element dynamic_variable_name for_statement
		foreach_statement property_declaration property_element property_hook property_hook_list
		property_promotion_parameter reference_assignment_expression static_variable_declaration`,
	"powershell": `assignment_expression braced_variable catch_clauses catch_type_list class_property_definition
		for_condition for_initializer for_iterator for_statement foreach_parameter foreach_statement
		invokation_foreach_expression left_assignment_expression range_argument_expression range_expression
		variable`,
	"promql": `range_selection range_vector_selector subquery_range_selection`,
	"ql":     `field range variable`,
	"ruby": `class_variable expression_reference_pattern global_variable instance_variable range rescue_modifier
		right_assignment_list test_pattern variable_reference_pattern`,
	"rust": `base_field_initializer const_block const_parameter field_declaration field_declaration_list
		field_initializer field_initializer_list for_lifetimes ordered_field_declaration_list range_expression
		range_pattern remaining_field_pattern shorthand_field_initializer token_binding_pattern
		token_repetition_pattern token_tree_pattern type_binding`,
	"scala":    `for_expression`,
	"solidity": `for_statement struct_field_assignment yul_assignment yul_for_statement yul_variable_declaration`,
	"swift": `catch_keyword computed_property for_statement_await fully_open_range open_end_range_expression
		open_start_range_expression property_behavior_modifier property_modifier protocol_property_declaration
		protocol_property_requirements range_expression unused_for_backward_compatibility`,
	"typescript": `computed_property_name enum_assignment for_statement meta_property private_property_identifier
		property_signature public_field_definition regex_pattern shorthand_property_identifier`,
}

// Every non-structural language with a call graph has a binding rule, every
// node and field named in bindingRules exists in its grammar, and every node
// of the grammar whose name suggests a value binding is either handled by
// bindingRules/extract or explicitly listed in nonBindingNodes.
func TestBindingsCoverTheGrammars(t *testing.T) {
	sounds := strings.Fields("var variable let val const local assign assignment declarator binding bind for foreach range catch except rescue pattern destructur field property enumerator")
	for _, lang := range slices.Sorted(maps.Keys(providers)) {
		d := providers[lang]
		if d.scope == structural || lang == "vue" {
			continue
		}
		rule, ok := bindingRules[lang]
		if !ok {
			t.Errorf("%s: missing entry in bindingRules", lang)
			continue
		}
		grammar := grammars.DetectLanguageByName(lang).Language()
		known := map[string]bool{}
		for i, name := range grammar.SymbolNames {
			if m := grammar.SymbolMetadata; i >= len(m) || !m[i].Named || !m[i].Visible || known[name] {
				continue
			}
			known[name] = true
		}
		fields := map[string]bool{}
		for _, f := range grammar.FieldNames {
			fields[f] = true
		}

		handled := map[string]bool{}
		for _, form := range rule.forms {
			if !known[form.kind] {
				t.Errorf("%s: bindingRules form kind %q does not exist in grammar", lang, form.kind)
			}
			handled[form.kind] = true
			for _, tgt := range strings.Fields(form.target) {
				if !fields[tgt] && !known[tgt] {
					t.Errorf("%s: bindingRules form %q target %q is neither a field nor a node in grammar", lang, form.kind, tgt)
				}
			}
		}
		for _, name := range strings.Fields(rule.blocks + " " + rule.selfOnly + " " + rule.hoistVar) {
			if !known[name] {
				t.Errorf("%s: bindingRules node %q does not exist in grammar", lang, name)
			}
		}
		nonBind := map[string]bool{}
		for _, name := range strings.Fields(nonBindingNodes[lang]) {
			if !known[name] {
				t.Errorf("%s: nonBindingNodes lists nonexistent node %q", lang, name)
			}
			nonBind[name] = true
		}

		var missing []string
		for name := range known {
			if handled[name] || nonBind[name] || isBindingLeaf(name) || isIgnoredBinding(name) || isNonBindingTarget(name) || has(bindingContainers, name) || has(skipBindingKinds, name) {
				continue
			}
			if _, ok := singleBindingChild[name]; ok {
				continue
			}
			parts := strings.FieldsFunc(split(name), func(r rune) bool { return r == '_' })
			if slices.ContainsFunc(parts, func(p string) bool { return slices.Contains(sounds, p) }) {
				missing = append(missing, name)
			}
		}
		slices.Sort(missing)
		if len(missing) > 0 {
			t.Errorf("%s: unaccounted binding-like nodes (%d): %s", lang, len(missing), strings.Join(missing, " "))
		}
	}
}

// bindingFormSamples has one snippet per (language, bindForm.kind) in
// bindingRules. Every snippet declares an outer function named seed, binds a
// local or member value named seed using that exact construct, and calls seed()
// inside the binding's reach.
var bindingFormSamples = map[string]map[string]string{
	"apex": {
		"variable_declarator":    "class A { static void seed() {} static void go() { Integer seed = 1; seed(); } }",
		"field_declaration":      "class A { static void seed() {} class B { Integer seed; void go() { seed(); } } }",
		"enhanced_for_statement": "class A { static void seed() {} static void go(List<Integer> xs) { for (Integer seed : xs) { seed(); } } }",
		"catch_clause":           "class A { static void seed() {} static void go() { try {} catch (Exception seed) { seed(); } } }",
		"assignment_expression":  "class A { static void seed() {} static void go() { seed = 1; seed(); } }",
	},
	"c": {
		"init_declarator":       "int seed() { return 1; } int go() { int (*seed)() = 0; return seed(); }",
		"declaration":           "int seed() { return 1; } int go() { int (*seed)(); return seed(); }",
		"assignment_expression": "int seed() { return 1; } int go() { seed = 0; return seed(); }",
	},
	"c_sharp": {
		"variable_declarator":   "class A { static int seed() => 1; void go() { var seed = 1; seed(); } }",
		"field_declaration":     "class A { static int seed() => 1; class B { int seed; void go() { seed(); } } }",
		"event_field_declaration": "class A { static int seed() => 1; class B { event System.Action seed; void go() { seed(); } } }",
		"foreach_statement":     "class A { static int seed() => 1; void go(int[] xs) { foreach (var seed in xs) { seed(); } } }",
		"catch_declaration":     "class A { static int seed() => 1; void go() { try {} catch (System.Exception seed) { seed(); } } }",
		"declaration_expression": "class A { static int seed() => 1; void go() { f(out var seed); seed(); } }",
		"declaration_pattern":   "class A { static int seed() => 1; void go(object x) { if (x is int seed) { seed(); } } }",
		"var_pattern":           "class A { static int seed() => 1; void go((int, int) x) { if (x is var (seed, y)) { seed(); } } }",
		"let_clause":            "class A { static int seed() => 1; void go(int[] xs) { var q = from x in xs let seed = x select seed(); } }",
		"property_declaration":  "class A { static int seed() => 1; class B { int seed { get; set; } void go() { seed(); } } }",
		"assignment_expression": "class A { static int seed() => 1; void go() { seed = 1; seed(); } }",
	},
	"cairo": {
		"let_declaration":          "fn seed() -> u32 { 1 } fn go() { let seed = 2; seed(); }",
		"let_condition":            "fn seed() -> u32 { 1 } fn go(x: Option<u32>) { if let Option::Some(seed) = x { seed(); } }",
		"const_item":               "fn seed() -> u32 { 1 } fn go() { const seed: u32 = 2; seed(); }",
		"for_expression":           "fn seed() -> u32 { 1 } fn go(xs: Array<u32>) { for seed in xs { seed(); } }",
		"match_arm":                "fn seed() -> u32 { 1 } fn go(x: Option<u32>) { match x { Option::Some(seed) => seed(), Option::None => 0 }; }",
		"assignment_expression":    "fn seed() -> u32 { 1 } fn go() { seed = 2; seed(); }",
		"compound_assignment_expr": "fn seed() -> u32 { 1 } fn go() { seed += 2; seed(); }",
	},
	"circom": {
		"variable_declaration_statement":  "function seed() { return 1; } function go() { var seed = 2; return seed(); }",
		"signal_declaration_statement":    "function seed() { return 1; } template T() { signal seed; var x = seed(); }",
		"component_declaration_statement": "function seed() { return 1; } template T() { component seed; var x = seed(); }",
		"assignment_expression":           "function seed() { return 1; } function go() { seed = 2; return seed(); }",
	},
	"cpp": {
		"init_declarator":               "int seed() { return 1; } int go() { auto seed = [] { return 2; }; return seed(); }",
		"declaration":                   "int seed() { return 1; } int go() { int seed; return seed(); }",
		"field_declaration":             "int seed() { return 1; } struct A { int (*seed)(); int go() { return seed(); } };",
		"for_range_loop":                "int seed() { return 1; } void go(int xs) { for (auto seed : xs) { seed(); } }",
		"catch_clause":                  "int seed() { return 1; } void go() { try {} catch (int seed) { seed(); } }",
		"structured_binding_declarator": "int seed() { return 1; } void go(int p) { auto [seed, other] = p; seed(); }",
		"assignment_expression":         "int seed() { return 1; } int go() { seed = 0; return seed(); }",
	},
	"dart": {
		"initialized_variable_definition":     "int seed() => 1; int go() { var seed = () => 2; return seed(); }",
		"static_final_declaration":            "int seed() => 1; class A { static const seed = 2; int go() => seed(); }",
		"pattern_variable_declaration":        "int seed() => 1; int go(List xs) { var [seed] = xs; return seed(); }",
		"pattern_assignment":                  "int seed() => 1; int go(List xs) { [seed] = xs; return seed(); }",
		"for_loop_parts":                      "int seed() => 1; void go(List xs) { for (var seed in xs) { seed(); } }",
		"catch_parameters":                    "int seed() => 1; void go() { try {} catch (seed) { seed(); } }",
		"assignment_expression":               "int seed() => 1; int go() { seed = 2; return seed(); }",
	},
	"elixir": {
		"stab_clause": "defmodule A do def seed(), do: 1\n def go(x) do case x do seed -> seed() end end end",
	},
	"go": {
		"short_var_declaration": "package a\nfunc seed() {}\nfunc go() { seed := func() {}; seed() }",
		"var_spec":              "package a\nfunc seed() {}\nfunc go() { var seed func(); seed() }",
		"const_spec":            "package a\nfunc seed() {}\nfunc go() { const seed = 1; seed() }",
		"range_clause":          "package a\nfunc seed() {}\nfunc go(xs []func()) { for _, seed := range xs { seed() } }",
		"receive_statement":     "package a\nfunc seed() {}\nfunc go(ch chan func()) { select { case seed := <-ch: seed() } }",
		"assignment_statement":  "package a\nfunc seed() {}\nfunc go() { seed = func() {}; seed() }",
	},
	"groovy": {
		"declaration":    "def seed() { 1 }\ndef go() { def seed = { 2 }; seed() }",
		"for_in_loop":    "def seed() { 1 }\ndef go(xs) { for (seed in xs) { seed() } }",
		"for_parameters": "def seed() { 1 }\ndef go() { for (int seed = 0; seed < 1; seed++) { seed() } }",
		"assignment":     "def seed() { 1 }\ndef go() { seed = { 2 }; seed() }",
	},
	"java": {
		"variable_declarator":    "class A { static int seed() { return 1; } void go() { int seed = 2; seed(); } }",
		"field_declaration":      "class A { static int seed() { return 1; } class B { int seed; void go() { seed(); } } }",
		"enhanced_for_statement": "class A { static int seed() { return 1; } void go(int[] xs) { for (int seed : xs) { seed(); } } }",
		"catch_formal_parameter": "class A { static int seed() { return 1; } void go() { try {} catch (Exception seed) { seed(); } } }",
		"resource":               "class A { static int seed() { return 1; } void go() { try (var seed = open()) { seed(); } } }",
		"pattern":                "class A { static int seed() { return 1; } void go(Object x) { switch (x) { case String seed -> seed(); default -> {} } } }",
		"assignment_expression":  "class A { static int seed() { return 1; } void go() { seed = 2; seed(); } }",
	},
	"javascript": {
		"variable_declarator":             "function seed() { return 1 }\nfunction go(ctx) { const { seed } = ctx; return seed() }",
		"assignment_expression":           "function seed() { return 1 }\nfunction go() { seed = () => 2; return seed() }",
		"augmented_assignment_expression": "function seed() { return 1 }\nfunction go() { seed ||= () => 2; return seed() }",
		"for_in_statement":                "function seed() { return 1 }\nfunction go(xs) { for (const seed of xs) { seed() } }",
		"catch_clause":                    "function seed() { return 1 }\nfunction go() { try {} catch (seed) { seed() } }",
	},
	"jsonnet": {
		"bind":    "local seed() = 1; { a: local seed = 2; seed() }",
		"forspec": "local seed() = 1; [seed() for seed in [1]]",
	},
	"julia": {
		"assignment":                     "function seed()\n 1\nend\nfunction go()\n seed = () -> 2\n seed()\nend",
		"compound_assignment_expression": "function seed()\n 1\nend\nfunction go()\n seed += 2\n seed()\nend",
		"local_statement":                "function seed()\n 1\nend\nfunction go()\n local seed = 2\n seed()\nend",
		"const_statement":                "function seed()\n 1\nend\nconst seed = 2\nfunction go()\n seed()\nend",
		"for_binding":                    "function seed()\n 1\nend\nfunction go(xs)\n for seed in xs\n  seed()\n end\nend",
		"catch_clause":                   "function seed()\n 1\nend\nfunction go()\n try\n catch seed\n  seed()\n end\nend",
	},
	"kotlin": {
		"property_declaration": "fun seed(): Int = 1\nfun go(): Int { val seed = { 2 }; return seed() }",
		"for_statement":        "fun seed(): Int = 1\nfun go(xs: List<() -> Int>) { for (seed in xs) { seed() } }",
		"catch_block":          "fun seed(): Int = 1\nfun go() { try {} catch (seed: Exception) { seed() } }",
		"class_parameter":      "fun seed(): Int = 1\nclass A(val seed: () -> Int) { fun go(): Int = seed() }",
		"lambda_parameters":    "fun seed(): Int = 1\nval g = { seed: () -> Int -> seed() }",
		"assignment":           "fun seed(): Int = 1\nfun go(): Int { seed = { 2 }; return seed() }",
	},
	"lua": {
		"variable_declaration": "function seed() return 1 end\nfunction go() local seed\n return seed() end",
		"assignment_statement": "function seed() return 1 end\nfunction go() local seed = function() return 2 end\n return seed() end",
		"for_generic_clause":   "function seed() return 1 end\nfunction go(xs) for _, seed in pairs(xs) do seed() end end",
		"for_numeric_clause":   "function seed() return 1 end\nfunction go() for seed = 1, 2 do seed() end end",
	},
	"move": {
		"let_expression":    "module 0x1::M { fun seed(): u64 { 1 } fun go(): u64 { let seed = 2; seed() } }",
		"for_expression":    "module 0x1::M { fun seed(): u64 { 1 } fun go() { for (seed in 0..2) { seed(); }; } }",
		"assign_expression": "module 0x1::M { fun seed(): u64 { 1 } fun go(): u64 { seed = 2; seed() } }",
	},
	"ocaml": {
		"let_binding":    "let seed x = x\nlet go () = let seed = 2 in seed 1",
		"match_case":     "let seed x = x\nlet go y = match y with seed -> seed 1",
		"for_expression": "let seed x = x\nlet go () = for seed = 1 to 2 do seed 1 done",
	},
	"python": {
		"assignment":           "def seed():\n    return 1\ndef go():\n    seed = lambda: 2\n    return seed()\n",
		"augmented_assignment": "def seed():\n    return 1\ndef go():\n    seed += 1\n    return seed()\n",
		"named_expression":     "def seed():\n    return 1\ndef go(x):\n    if (seed := x):\n        return seed()\n",
		"for_statement":        "def seed():\n    return 1\ndef go(xs):\n    for seed in xs:\n        seed()\n",
		"for_in_clause":        "def seed():\n    return 1\ndef go(xs):\n    return [seed() for seed in xs]\n",
		"as_pattern":           "def seed():\n    return 1\ndef go(ctx):\n    with ctx as seed:\n        seed()\n",
		"except_clause":        "def seed():\n    return 1\ndef go():\n    try:\n        pass\n    except Exception as seed:\n        seed()\n",
		"case_pattern":         "def seed():\n    return 1\ndef go(x):\n    match x:\n        case seed:\n            seed()\n",
	},
	"ql": {
		"varDecl": "predicate seed() { any() }\npredicate go() { exists(int seed | seed()) }",
	},
	"r": {
		"binary_operator": "seed <- function() 1\ngo <- function() { seed <- 2; seed() }",
		"for_statement":   "seed <- function() 1\ngo <- function(xs) { for (seed in xs) { seed() } }",
	},
	"ruby": {
		"assignment":          "def seed; 1 end\ndef go; seed = 2; seed() end",
		"operator_assignment": "def seed; 1 end\ndef go; seed ||= 2; seed() end",
		"for":                 "def seed; 1 end\ndef go(xs); for seed in xs do seed() end end",
		"rescue":              "def seed; 1 end\ndef go; begin; rescue => seed; seed() end end",
		"block_parameters":    "def seed; 1 end\ndef go(xs); xs.each { |seed| seed() } end",
	},
	"rust": {
		"let_declaration":          "fn seed() -> i32 { 1 }\nfn go() -> i32 { let seed = || 2; seed() }",
		"let_condition":            "fn seed() -> i32 { 1 }\nfn go(x: Option<fn() -> i32>) { if let Some(seed) = x { seed(); } }",
		"const_item":               "fn seed() -> i32 { 1 }\nfn go() -> i32 { const seed: i32 = 2; seed() }",
		"for_expression":           "fn seed() -> i32 { 1 }\nfn go(xs: Vec<fn() -> i32>) { for seed in xs { seed(); } }",
		"match_arm":                "fn seed() -> i32 { 1 }\nfn go(x: Option<fn() -> i32>) { match x { Some(seed) => { seed(); } None => {} } }",
		"closure_parameters":       "fn seed() -> i32 { 1 }\nfn go() { let g = |seed: fn() -> i32| seed(); }",
		"assignment_expression":    "fn seed() -> i32 { 1 }\nfn go() { seed = 2; seed(); }",
		"compound_assignment_expr": "fn seed() -> i32 { 1 }\nfn go() { seed += 2; seed(); }",
	},
	"scala": {
		"val_definition":        "object M { def seed(): Int = 1\n def go(): Int = { val seed = () => 2; seed() } }",
		"var_definition":        "object M { def seed(): Int = 1\n def go(): Int = { var seed = () => 2; seed() } }",
		"val_declaration":       "object M { def seed(): Int = 1\n trait A { val seed: () => Int\n def go(): Int = seed() } }",
		"var_declaration":       "object M { def seed(): Int = 1\n trait A { var seed: () => Int\n def go(): Int = seed() } }",
		"enumerator":            "object M { def seed(): Int = 1\n def go(xs: List[() => Int]) = for (seed <- xs) yield seed() }",
		"case_clause":           "object M { def seed(): Int = 1\n def go(x: Any) = x match { case seed => seed() } }",
		"class_parameter":       "object M { def seed(): Int = 1\n class A(seed: () => Int) { def go(): Int = seed() } }",
		"binding":               "object M { def seed(): Int = 1\n val g = (seed: () => Int) => seed() }",
		"assignment_expression": "object M { def seed(): Int = 1\n def go(): Int = { seed = () => 2; seed() } }",
	},
	"solidity": {
		"variable_declaration_statement":  "function seed() {} contract A { function go() public { uint seed = 1; seed(); } }",
		"state_variable_declaration":      "function seed() {} contract A { uint seed; function go() public { seed(); } }",
		"constant_variable_declaration":   "function seed() {} uint constant seed = 1; contract A { function go() public { seed(); } }",
		"catch_clause":                    "function seed() {} contract A { function go() public { try this.x() {} catch (bytes memory seed) { seed(); } } }",
		"assignment_expression":           "function seed() {} contract A { function go() public { seed = 1; seed(); } }",
		"augmented_assignment_expression": "function seed() {} contract A { function go() public { seed += 1; seed(); } }",
	},
	"swift": {
		"property_declaration":  "func seed() -> Int { return 1 }\nfunc go() -> Int { let seed = { 2 }; return seed() }",
		"for_statement":         "func seed() -> Int { return 1 }\nfunc go(xs: [() -> Int]) { for seed in xs { seed() } }",
		"catch_block":           "func seed() -> Int { return 1 }\nfunc go() { do {} catch let seed { seed() } }",
		"value_binding_pattern": "func seed() -> Int { return 1 }\nfunc go(x: Int?) { if case let seed = x { seed() } }",
		"assignment":            "func seed() -> Int { return 1 }\nfunc go() -> Int { seed = { 2 }; return seed() }",
	},
	"typescript": {
		"variable_declarator":             "function seed() { return 1 }\nfunction go(ctx: { seed: () => number }) { const { seed } = ctx; return seed() }",
		"assignment_expression":           "function seed() { return 1 }\nfunction go() { seed = () => 2; return seed() }",
		"augmented_assignment_expression": "function seed() { return 1 }\nfunction go() { seed ||= () => 2; return seed() }",
		"for_in_statement":                "function seed() { return 1 }\nfunction go(xs: Array<() => number>) { for (const seed of xs) { seed() } }",
		"catch_clause":                    "function seed() { return 1 }\nfunction go() { try {} catch (seed) { seed() } }",
	},
}

// TestEveryBindingFormHidesOuterFunction generates one subtest per binding
// construct in bindingRules and verifies that an outer function named seed is
// hidden by a local or member binding of that exact construct.
func TestEveryBindingFormHidesOuterFunction(t *testing.T) {
	for _, lang := range slices.Sorted(maps.Keys(bindingRules)) {
		rule := bindingRules[lang]
		if lang == "vue" || len(rule.forms) == 0 {
			continue
		}
		grammar := grammars.DetectLanguageByName(lang).Language()
		for _, form := range rule.forms {
			t.Run(lang+"/"+form.kind, func(t *testing.T) {
				src, ok := bindingFormSamples[lang][form.kind]
				if !ok {
					t.Fatalf("missing sample in bindingFormSamples[%q][%q]", lang, form.kind)
				}
				d := indexTestUnit(t, lang, grammar, src)
				foundForm := false
				callNode := -1
				for i, n := range d.unit.nodes {
					if n.Kind == form.kind {
						foundForm = true
					}
					if d.callSite(i) && strings.Contains(d.unit.target(i), "seed") {
						callNode = i
					}
				}
				if !foundForm {
					t.Fatalf("sample for %s/%s did not parse any %q node", lang, form.kind, form.kind)
				}
				if callNode < 0 {
					t.Fatalf("sample for %s/%s had no call site targeting seed", lang, form.kind)
				}
				ref := d.callReference(callNode)
				if proven(ref.options, ref.basis) {
					t.Fatalf("call to seed in %s/%s was proven to %q, want open/shadowed", lang, form.kind, ref.options[0].qualified)
				}
			})
		}
	}
}

// TestUnreadableBindingFormLeavesCallOpen verifies the inverted proof: a
// binding construct whose target cannot be read leaves calls in its reach open.
func TestUnreadableBindingFormLeavesCallOpen(t *testing.T) {
	grammar := grammars.DetectLanguageByName("javascript").Language()
	src := "function seed() { return 1 }\nfunction go(x) { const a = x; return seed() }\n"
	d := indexTestUnit(t, "javascript", grammar, src)
	// Mark the variable_declarator as damaged (unreadable) and re-run slots.
	d.bindings = nameBindings{}
	for i := range d.unit.nodes {
		if d.unit.nodes[i].Kind == "variable_declarator" {
			d.unit.nodes[i].Damage = 1
		}
	}
	for i := range d.unit.nodes {
		d.slots(i)
	}
	callNode := -1
	for i := range d.unit.nodes {
		if d.callSite(i) && d.unit.target(i) == "seed" {
			callNode = i
		}
	}
	if callNode < 0 {
		t.Fatal("expected call site for seed")
	}
	ref := d.callReference(callNode)
	if proven(ref.options, ref.basis) {
		t.Fatalf("call to seed with unreadable binding was proven to %q, want open", ref.options[0].qualified)
	}
}

func indexTestUnit(t *testing.T, lang string, grammar *gotreesitter.Language, src string) *document {
	t.Helper()
	parser := gotreesitter.NewParser(grammar)
	tree, err := parser.Parse([]byte(src))
	if err != nil {
		t.Fatalf("parse %s: %v", lang, err)
	}
	root := tree.RootNode()
	var nodes []Node
	var walk func(n *gotreesitter.Node, parent int, field string)
	walk = func(n *gotreesitter.Node, parent int, field string) {
		idx := len(nodes)
		pt := n.StartPoint()
		nodes = append(nodes, Node{
			Kind:   n.Type(grammar),
			Field:  field,
			Start:  int(n.StartByte()),
			End:    int(n.EndByte()),
			Line:   int(pt.Row) + 1,
			Column: int(pt.Column) + 1,
			Parent: parent,
		})
		for i := 0; i < int(n.ChildCount()); i++ {
			ch := n.Child(i)
			if ch == nil || !ch.IsNamed() {
				continue
			}
			walk(ch, idx, n.FieldNameForChild(i, grammar))
		}
	}
	walk(root, -1, "")
	file := File{Path: "a." + lang, Lang: lang}
	u, err := compact(file, []byte(src), Syntax{Nodes: nodes})
	if err != nil {
		t.Fatalf("compact %s: %v", lang, err)
	}
	a := newAnalysis(rows{}, demand{"calls": true, "definitions": true})
	a.origins = a
	if err := a.index(context.Background(), "", u); err != nil {
		t.Fatalf("index %s: %v", lang, err)
	}
	d := a.docs[0]
	for i := range d.unit.nodes {
		d.formImport(i)
		d.loadImport(i)
		d.slots(i)
	}
	return d
}
