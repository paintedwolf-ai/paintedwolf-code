package graph

var webBindingRule = bindingRule{
	forms: []bindForm{
		{kind: "variable_declarator", target: "name", reach: reachBlock},
		{kind: "assignment_expression", target: "left", reach: reachAfterBlock, assign: true},
		{kind: "augmented_assignment_expression", target: "left", reach: reachAfterBlock, assign: true},
		{kind: "for_in_statement", target: "left", reach: reachInside},
		{kind: "catch_clause", target: "parameter", reach: reachInside},
	},
	blocks:   "statement_block for_statement switch_body catch_clause",
	blockFns: true,
	selfOnly: "function_expression class",
	hoistVar: "variable_declaration",
}

// bindingRules has an entry for every non-structural language with a call graph.
// Languages whose variables are separated from bare function calls by a sigil
// (bash, hack, perl, php, powershell) or have no local bindings (promql) have
// empty form lists.
var bindingRules = map[string]bindingRule{
	"apex": {
		forms: []bindForm{
			{kind: "variable_declarator", target: "name", reach: reachBlock},
			{kind: "field_declaration", target: "declarator", reach: reachScope},
			{kind: "enhanced_for_statement", target: "name", reach: reachInside},
			{kind: "catch_clause", target: "formal_parameter", reach: reachInside},
			{kind: "assignment_expression", target: "left", reach: reachAfterBlock, assign: true},
		},
		blocks: "block for_statement enhanced_for_statement",
	},
	"bash": {},
	"c": {
		forms: []bindForm{
			{kind: "init_declarator", target: "declarator", reach: reachBlock},
			{kind: "declaration", target: "declarator", reach: reachBlock},
			{kind: "assignment_expression", target: "left", reach: reachAfterBlock, assign: true},
		},
		blocks: "compound_statement for_statement",
	},
	"c_sharp": {
		forms: []bindForm{
			{kind: "variable_declarator", target: "name", reach: reachBlock},
			{kind: "field_declaration", target: "variable_declaration", reach: reachScope},
			{kind: "event_field_declaration", target: "variable_declaration", reach: reachScope},
			{kind: "foreach_statement", target: "left", reach: reachInside},
			{kind: "catch_declaration", target: "name", reach: reachBlock},
			{kind: "declaration_expression", target: "name", reach: reachBlock},
			{kind: "declaration_pattern", target: "name", reach: reachBlock},
			{kind: "var_pattern", target: "", reach: reachBlock},
			{kind: "let_clause", target: "name", reach: reachBlock},
			{kind: "property_declaration", target: "name", reach: reachScope},
			{kind: "assignment_expression", target: "left", reach: reachAfterBlock, assign: true},
		},
		blocks:   "block catch_clause for_statement foreach_statement using_statement switch_section",
		blockFns: true,
	},
	"cairo": {
		forms: []bindForm{
			{kind: "let_declaration", target: "pattern", reach: reachAfterBlock},
			{kind: "let_condition", target: "pattern", reach: reachBlock},
			{kind: "const_item", target: "name", reach: reachScope},
			{kind: "for_expression", target: "pattern", reach: reachInside},
			{kind: "match_arm", target: "pattern", reach: reachInside},
			{kind: "assignment_expression", target: "left", reach: reachAfterBlock, assign: true},
			{kind: "compound_assignment_expr", target: "left", reach: reachAfterBlock, assign: true},
		},
		blocks:   "block",
		blockFns: true,
	},
	"circom": {
		forms: []bindForm{
			{kind: "variable_declaration_statement", target: "name", reach: reachBlock},
			{kind: "signal_declaration_statement", target: "name", reach: reachScope},
			{kind: "component_declaration_statement", target: "name", reach: reachScope},
			{kind: "assignment_expression", target: "", reach: reachAfterBlock, assign: true},
		},
		blocks: "for_statement",
	},
	"clojure":    {},
	"commonlisp": {},
	"cpp": {
		forms: []bindForm{
			{kind: "init_declarator", target: "declarator", reach: reachBlock},
			{kind: "declaration", target: "declarator", reach: reachBlock},
			{kind: "field_declaration", target: "declarator", reach: reachScope},
			{kind: "for_range_loop", target: "declarator", reach: reachInside},
			{kind: "catch_clause", target: "parameters", reach: reachInside},
			{kind: "structured_binding_declarator", target: "", reach: reachBlock},
			{kind: "assignment_expression", target: "left", reach: reachAfterBlock, assign: true},
		},
		blocks: "compound_statement for_statement for_range_loop if_statement switch_statement",
	},
	"dart": {
		forms: []bindForm{
			{kind: "initialized_variable_definition", target: "name", reach: reachBlock},
			{kind: "static_final_declaration", target: "identifier", reach: reachScope},
			{kind: "pattern_variable_declaration", target: "", reach: reachBlock},
			{kind: "pattern_assignment", target: "", reach: reachAfterBlock},
			{kind: "for_loop_parts", target: "name", reach: reachBlock},
			{kind: "catch_parameters", target: "", reach: reachBlock},
			{kind: "assignment_expression", target: "left", reach: reachAfterBlock, assign: true},
		},
		blocks:   "block catch_clause try_statement for_statement",
		blockFns: true,
	},
	"elixir": {
		forms: []bindForm{
			{kind: "stab_clause", target: "left", reach: reachInside},
		},
	},
	"go": {
		forms: []bindForm{
			{kind: "short_var_declaration", target: "left", reach: reachAfterBlock},
			{kind: "var_spec", target: "name", reach: reachBlock},
			{kind: "const_spec", target: "name", reach: reachBlock},
			{kind: "range_clause", target: "left", reach: reachBlock},
			{kind: "receive_statement", target: "left", reach: reachBlock},
			{kind: "assignment_statement", target: "left", reach: reachAfterBlock, assign: true},
		},
		blocks: "block for_statement if_statement expression_switch_statement type_switch_statement expression_case communication_case default_case",
	},
	"groovy": {
		forms: []bindForm{
			{kind: "declaration", target: "name", reach: reachBlock},
			{kind: "for_in_loop", target: "variable", reach: reachInside},
			{kind: "for_parameters", target: "", reach: reachBlock},
			{kind: "assignment", target: "", reach: reachAfterBlock, assign: true},
		},
		blocks: "closure",
	},
	"hack": {},
	"java": {
		forms: []bindForm{
			{kind: "variable_declarator", target: "name", reach: reachBlock},
			{kind: "field_declaration", target: "declarator", reach: reachScope},
			{kind: "enhanced_for_statement", target: "name", reach: reachInside},
			{kind: "catch_formal_parameter", target: "name", reach: reachBlock},
			{kind: "resource", target: "name", reach: reachBlock},
			{kind: "pattern", target: "", reach: reachBlock},
			{kind: "assignment_expression", target: "left", reach: reachAfterBlock, assign: true},
		},
		blocks: "block catch_clause for_statement enhanced_for_statement try_with_resources_statement switch_block_statement_group switch_rule",
	},
	"javascript": webBindingRule,
	"jsonnet": {
		forms: []bindForm{
			{kind: "bind", target: "id", reach: reachBlock},
			{kind: "forspec", target: "id", reach: reachScope},
		},
		blocks: "local_bind object",
	},
	"julia": {
		forms: []bindForm{
			{kind: "assignment", target: "", reach: reachAfterBlock, assign: true},
			{kind: "compound_assignment_expression", target: "", reach: reachAfterBlock, assign: true},
			{kind: "local_statement", target: "", reach: reachBlock},
			{kind: "const_statement", target: "", reach: reachBlock},
			{kind: "for_binding", target: "", reach: reachBlock},
			{kind: "catch_clause", target: "", reach: reachInside},
		},
		blocks: "for_statement while_statement let_statement try_statement",
	},
	"kotlin": {
		forms: []bindForm{
			{kind: "property_declaration", target: "variable_declaration multi_variable_declaration", reach: reachBlock},
			{kind: "for_statement", target: "variable_declaration multi_variable_declaration", reach: reachInside},
			{kind: "catch_block", target: "simple_identifier", reach: reachInside},
			{kind: "class_parameter", target: "simple_identifier", reach: reachScope},
			{kind: "lambda_parameters", target: "", reach: reachScope},
			{kind: "assignment", target: "directly_assignable_expression", reach: reachAfterBlock, assign: true},
		},
		blocks:   "statements for_statement when_entry",
		blockFns: true,
	},
	"lua": {
		forms: []bindForm{
			{kind: "variable_declaration", target: "variable_list", reach: reachAfterBlock},
			{kind: "assignment_statement", target: "variable_list", reach: reachAfterBlock, assign: true},
			{kind: "for_generic_clause", target: "variable_list", reach: reachBlock},
			{kind: "for_numeric_clause", target: "name", reach: reachBlock},
		},
		blocks:   "block for_statement do_statement if_statement while_statement repeat_statement",
		blockFns: true,
	},
	"move": {
		forms: []bindForm{
			{kind: "let_expression", target: "bind", reach: reachAfterBlock},
			{kind: "for_expression", target: "bind", reach: reachInside},
			{kind: "assign_expression", target: "lhs", reach: reachAfterBlock, assign: true},
		},
		blocks: "block",
	},
	"ocaml": {
		forms: []bindForm{
			{kind: "let_binding", target: "pattern", reach: reachAfterScope},
			{kind: "match_case", target: "pattern", reach: reachInside},
			{kind: "for_expression", target: "value_pattern", reach: reachInside},
		},
		blocks: "let_expression",
	},
	"perl":       {},
	"php":        {},
	"powershell": {},
	"promql":     {},
	"python": {
		forms: []bindForm{
			{kind: "assignment", target: "left", reach: reachScope, assign: true},
			{kind: "augmented_assignment", target: "left", reach: reachScope, assign: true},
			{kind: "named_expression", target: "name", reach: reachScope},
			{kind: "for_statement", target: "left", reach: reachScope},
			{kind: "for_in_clause", target: "left", reach: reachScope},
			{kind: "as_pattern", target: "alias", reach: reachScope},
			{kind: "except_clause", target: "as_pattern", reach: reachScope},
			{kind: "case_pattern", target: "", reach: reachScope},
		},
	},
	"ql": {
		forms: []bindForm{
			{kind: "varDecl", target: "varName", reach: reachScope},
		},
	},
	"r": {
		forms: []bindForm{
			{kind: "binary_operator", target: "lhs", reach: reachAfterScope, assign: true},
			{kind: "for_statement", target: "variable", reach: reachScope},
		},
	},
	"ruby": {
		forms: []bindForm{
			{kind: "assignment", target: "left", reach: reachAfterScope, assign: true},
			{kind: "operator_assignment", target: "left", reach: reachAfterScope, assign: true},
			{kind: "for", target: "pattern", reach: reachScope},
			{kind: "rescue", target: "variable", reach: reachScope},
			{kind: "block_parameters", target: "", reach: reachScope},
		},
	},
	"rust": {
		forms: []bindForm{
			{kind: "let_declaration", target: "pattern", reach: reachAfterBlock},
			{kind: "let_condition", target: "pattern", reach: reachBlock},
			{kind: "const_item", target: "name", reach: reachScope},
			{kind: "for_expression", target: "pattern", reach: reachInside},
			{kind: "match_arm", target: "pattern", reach: reachInside},
			{kind: "closure_parameters", target: "", reach: reachScope},
			{kind: "assignment_expression", target: "left", reach: reachAfterBlock, assign: true},
			{kind: "compound_assignment_expr", target: "left", reach: reachAfterBlock, assign: true},
		},
		blocks:   "block if_expression while_expression for_expression match_arm",
		blockFns: true,
	},
	"scala": {
		forms: []bindForm{
			{kind: "val_definition", target: "pattern", reach: reachBlock},
			{kind: "var_definition", target: "pattern", reach: reachBlock},
			{kind: "val_declaration", target: "name", reach: reachScope},
			{kind: "var_declaration", target: "name", reach: reachScope},
			{kind: "enumerator", target: "pattern", reach: reachBlock},
			{kind: "case_clause", target: "pattern", reach: reachInside},
			{kind: "class_parameter", target: "name", reach: reachScope},
			{kind: "binding", target: "name", reach: reachScope},
			{kind: "assignment_expression", target: "left", reach: reachAfterBlock, assign: true},
		},
		blocks:   "block for_expression case_clause",
		blockFns: true,
	},
	"scheme": {},
	"solidity": {
		forms: []bindForm{
			{kind: "variable_declaration_statement", target: "variable_declaration variable_declaration_tuple", reach: reachBlock},
			{kind: "state_variable_declaration", target: "name", reach: reachScope},
			{kind: "constant_variable_declaration", target: "name", reach: reachScope},
			{kind: "catch_clause", target: "parameter", reach: reachInside},
			{kind: "assignment_expression", target: "left", reach: reachAfterBlock, assign: true},
			{kind: "augmented_assignment_expression", target: "left", reach: reachAfterBlock, assign: true},
		},
		blocks: "block_statement for_statement",
	},
	"swift": {
		forms: []bindForm{
			{kind: "property_declaration", target: "name pattern", reach: reachBlock},
			{kind: "for_statement", target: "item", reach: reachInside},
			{kind: "catch_block", target: "pattern", reach: reachInside},
			{kind: "value_binding_pattern", target: "", reach: reachBlock},
			{kind: "assignment", target: "target", reach: reachAfterBlock, assign: true},
		},
		blocks:   "statements for_statement if_statement guard_statement while_statement switch_entry",
		blockFns: true,
	},
	"typescript": webBindingRule,
	"vue":        webBindingRule,
}

func isBindingLeaf(kind string) bool {
	return has("identifier field_identifier name simple_identifier property_identifier variable_name word Name shorthand_property_identifier_pattern shorthand_field_identifier value_name value_pattern varName id sym_lit symbol simple_name identifier_pattern", kind)
}

func isIgnoredBinding(kind string) bool {
	return has("wildcard_pattern ignored_pattern underscore_pattern complex_pattern discard unit comment literal number number_literal integer integer_literal string string_literal true false nil null none boolean_literal char_literal character_literal float_literal", kind)
}

func isNonBindingTarget(kind string) bool {
	return has("member_expression attribute field_expression selector_expression subscript_expression index_expression pointer_expression unary_expression call_expression navigation_expression member_access_expression element_access_expression property_access_expression scoped_property_access_expression dot_index_expression bracket_index_expression subscript binary_expression dereference_expression slice_expression", kind)
}

var singleBindingChild = map[string]string{
	"pair_pattern":                    "value",
	"assignment_pattern":              "left",
	"object_assignment_pattern":       "left",
	"default_parameter":               "name",
	"typed_default_parameter":         "name",
	"required_parameter":              "pattern",
	"optional_parameter":              "pattern",
	"init_declarator":                 "declarator",
	"field_pattern":                   "pattern name",
	"named_expression":                "name",
	"as_pattern":                      "alias",
	"keyword_pattern":                 "value",
	"parameter":                       "pattern name declarator",
	"variable_declarator":             "name",
	"spread_parameter":                "name",
	"catch_formal_parameter":          "name",
	"class_parameter":                 "name",
	"initialized_variable_definition": "name",
	"pattern_binding":                 "pattern",
	"binding":                         "name",
	"typed_pattern":                   "pattern",
	"captured_pattern":                "name",
}

const bindingContainers = `object_pattern array_pattern rest_pattern tuple_pattern list_pattern pattern_list
	expression_list variable_list tuple_struct_pattern struct_pattern slice_pattern or_pattern mut_pattern
	ref_pattern reference_pattern pointer_declarator reference_declarator array_declarator parenthesized_declarator
	function_declarator structured_binding_declarator attributed_declarator variadic_declarator
	parenthesized_pattern multi_variable_declaration variable_declarator_list tuple_pattern_element
	binding_pattern list_splat_pattern dictionary_splat_pattern splat_pattern destructured_left_assignment
	left_assignment_list destructured_parameter splat_parameter hash_splat_parameter keyword_parameter
	block_parameter rest_assignment parenthesized_expression dotted_name as_pattern_target case_pattern
	class_pattern constructor_pattern record_pattern alias_pattern cons_pattern variant_pattern
	varDecl formal_parameters parameters parameter_list block_parameters lambda_parameters closure_parameters
	closure_parameter_clause closure_parameter_list closure_parameter closure_shorthand_parameter
	function_value_parameters class_parameters case_class_pattern infix_pattern variable_pattern
	parenthesized_variable_designation single_variable_designation variable_designation variable_declaration
	variable_declaration_tuple bind_var bind_unpack bind_list bind_field bind_positional_unpack
	directly_assignable_expression value_binding_pattern pattern assignment assignment_expression compound_assignment_expression
	local_statement const_statement for_binding catch_clause catch_parameters for_parameters var_pattern
	pattern_variable_declaration pattern_assignment
	pattern_list_item vec_lit map_lit formal_parameter parameter parameter_declaration
	optional_parameter_declaration variadic_parameter_declaration typed_parameter optional_formal_parameter
	default_formal_parameter simple_formal_parameter normal_formal_parameter
	record_pattern_component type_pattern recursive_pattern is_pattern_expression
	cast_pattern map_pattern null_assert_pattern null_check_pattern
	array_binding_pattern list_binding_pattern record_binding_pattern labeled_tuple_element_binding_pattern
	labeled_tuple_element_pattern exception_pattern effect_pattern lazy_pattern local_open_pattern
	package_pattern polymorphic_variant_pattern tag_pattern
	dict_pattern union_pattern alternative_pattern find_pattern hash_pattern match_pattern exception_variable
	let_chain generic_pattern capture_pattern given_pattern named_pattern named_tuple_pattern repeat_pattern
	switch_pattern`

const skipBindingFields = "type value default_value initializer body condition arguments parameters return_type modifiers annotations visibility qualifier path module constructor class key operator"

const skipBindingKinds = `comment type_annotation type_identifier modifiers modifier annotation attribute
	visibility_modifier mutable_specifier type_arguments type_parameters generic_type primitive_type
	builtintype predefined_type integral_type scoped_type_identifier user_type nullable_type function_type
	array_type pointer_type reference_type slice_type map_type channel_type struct_type interface_type
	qualified_type type_specifier storage_class_specifier type_qualifier sized_type_specifier
	placeholder_type_specifier accessibility_modifier override_modifier readonly_modifier var_modifier val_modifier`
