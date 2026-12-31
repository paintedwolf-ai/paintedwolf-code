package graph

import (
	"slices"
	"strings"
	"testing"
	"unicode"

	"github.com/odvcencio/gotreesitter/grammars"
)

// without lists the nodes that sound like holders and hold no function of their
// own: types that only list fields or signatures, uses of a holder, and the
// bodies of holders that are listed themselves.
var without = map[string]string{
	"apex": `class_body class_literal enum_body enum_constant enum_declaration interface_body object_creation_expression
		with_record_visibility_expression with_record_visibility_param`,
	"c": `enum_specifier extension_expression storage_class_specifier struct_specifier union_specifier`,
	"c_sharp": `anonymous_object_creation_expression enum_declaration enum_member_declaration enum_member_declaration_list
		explicit_interface_specifier file_scoped_namespace_declaration implicit_object_creation_expression object_creation_expression`,
	"cairo":      `associated_impl enum_item enum_variant enum_variant_list struct_expression struct_item struct_pattern tuple_enum_pattern`,
	"commonlisp": `package_lit`,
	"cpp": `base_class_clause enum_specifier explicit_object_parameter_declaration extension_expression global_module_fragment_declaration
		module_declaration module_name module_partition namespace_alias_definition namespace_identifier nested_namespace_specifier
		private_module_fragment_declaration storage_class_specifier`,
	"dart": `class_body const_object_expression enum_body enum_constant extension_body interface library_export library_import library_name
		mixin mixin_application mixin_application_class object_pattern record_field record_literal record_pattern record_type
		record_type_field record_type_named_field`,
	"elixir": `struct`,
	"go":     `interface_type package_clause package_identifier struct_type`,
	"groovy": `groovy_package`,
	"hack": `abstract_enum_class_declaration enum_class_declaration enum_class_label enum_declaration module_attribute trait_alias_clause
		trait_select_clause trait_use_clause xhp_class_attribute xhp_class_identifier xhp_enum_type`,
	"java": `class_literal enum_body enum_body_declarations enum_constant exports_module_directive interface_body module_body
		module_declaration object_creation_expression opens_module_directive package_declaration provides_module_directive record_pattern
		record_pattern_body record_pattern_component requires_module_directive uses_module_directive`,
	"javascript": `class_body class_heritage class_static_block jsx_namespace_name namespace_export namespace_import object_assignment_pattern
		object_pattern`,
	"kotlin": `class_body class_modifier class_parameter companion_object enum_class_body package_header`,
	"move": `enum_declaration enum_variant module_body module_identity struct_declaration struct_fields struct_pattern use_module
		use_module_member use_module_members`,
	"ocaml": `class_application class_binding class_body_type class_function class_function_type class_initializer class_name class_path
		class_type_binding class_type_definition class_type_name class_type_path constrain_module constrain_module_type
		extended_module_path extension include_module include_module_type instantiated_class instantiated_class_type item_extension
		let_class_expression let_open_class_expression let_open_class_type module_application module_binding module_name module_parameter
		module_path module_type_constraint module_type_definition module_type_name module_type_of module_type_path object_copy_expression
		object_expression object_type open_module package_expression package_pattern package_type packed_module
		parenthesized_class_expression parenthesized_module_expression parenthesized_module_type quoted_extension quoted_item_extension
		record_binding_pattern record_declaration record_expression record_pattern typed_class_expression typed_module_expression`,
	"perl": `class_phaser_statement indirect_object package`,
	"php": `class_constant_access_expression class_interface_clause enum_case enum_declaration_list namespace_name namespace_use_clause
		namespace_use_declaration namespace_use_group object_creation_expression union_type`,
	"powershell": `class_attribute class_method_definition class_method_parameter class_method_parameter_list class_property_definition
		class_statement enum_member enum_statement`,
	"python": `class_pattern module union_pattern union_type`,
	"ql": `classMember className importModuleExpr moduleAliasBody moduleExpr moduleInstantiation moduleMember moduleName moduleParam
		typeUnionBody`,
	"r":    `namespace_operator`,
	"ruby": `class_variable singleton_method`,
	"rust": `enum_item enum_variant enum_variant_list foreign_mod_item higher_ranked_trait_bound removed_trait_bound struct_expression
		struct_item struct_pattern trait_bounds tuple_struct_pattern union_item`,
	"scala": `case_class_pattern class_parameter class_parameters enum_body enum_case_definitions full_enum_case namespace_selectors
		namespace_wildcard package_clause package_identifier simple_enum_case singleton_type`,
	"solidity": `call_struct_argument contract_body enum_body enum_declaration enum_value struct_body struct_declaration struct_expression
		struct_field_assignment struct_member`,
	"swift": `class_body enum_class_body enum_entry enum_type_parameters protocol_body protocol_composition_type protocol_function_declaration
		protocol_property_declaration protocol_property_requirements`,
	"typescript": `class_body class_heritage class_static_block enum_assignment enum_body enum_declaration interface_body interface_declaration
		namespace_export namespace_import object_assignment_pattern object_pattern object_type union_type`,
	"tsx": `class_body class_heritage class_static_block enum_assignment enum_body enum_declaration interface_body interface_declaration
		jsx_namespace_name namespace_export namespace_import object_assignment_pattern object_pattern object_type union_type`,
}

// Every node of a grammar that sounds as if it held declarations is either a
// holder or known to hold none, so that a form nobody thought of shows up here.
// What the list names exists in the grammar.
func TestHoldersCoverTheGrammars(t *testing.T) {
	sounds := strings.Fields("class interface trait struct enum union impl object module mod namespace protocol extension record contract library mixin package companion singleton")
	for lang, d := range providers {
		if d.scope == structural || lang == "vue" {
			continue
		}
		grammar := grammars.DetectLanguageByName(lang).Language()
		known := map[string]bool{}
		for i, name := range grammar.SymbolNames {
			if m := grammar.SymbolMetadata; i >= len(m) || !m[i].Named || !m[i].Visible || known[name] {
				continue
			}
			known[name] = true
			parts := strings.FieldsFunc(split(name), func(r rune) bool { return r == '_' })
			listed := holds(lang, name) || slices.Contains(strings.Fields(without[lang]), name)
			if !listed && slices.ContainsFunc(parts, func(p string) bool { return slices.Contains(sounds, p) }) {
				t.Errorf("%s: %s is neither a holder nor known to hold nothing", lang, name)
			}
		}
		h := holdings[lang]
		for _, name := range strings.Fields(h.open + " " + h.closed + " " + h.sealed + " " + h.unnamed + " " + without[lang]) {
			if !known[name] {
				t.Errorf("%s has no node %s", lang, name)
			}
		}
		for _, name := range strings.Fields(h.bases) {
			if !known[name] && !slices.Contains(grammar.FieldNames, name) {
				t.Errorf("%s has no node or field %s", lang, name)
			}
		}
		for _, name := range strings.Fields(h.sealed + " " + h.unnamed) {
			if !h.has(name) {
				t.Errorf("%s: %s is no holder", lang, name)
			}
		}
	}
}

// split separates the words of a node name.
func split(name string) string {
	var out strings.Builder
	for i, r := range name {
		if unicode.IsUpper(r) && i > 0 {
			out.WriteByte('_')
		}
		out.WriteRune(unicode.ToLower(r))
	}
	return out.String()
}
