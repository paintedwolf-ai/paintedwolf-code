package gtsqueries

// generalTagsQueries supplies declaration and call captures for general-purpose languages.
var generalTagsQueries = map[string]string{
	// --- General purpose ---
	"apex": `
(method_declaration name: (identifier) @name) @definition.method
(class_declaration name: (identifier) @name) @definition.class
(interface_declaration name: (identifier) @name) @definition.interface
(enum_declaration name: (identifier) @name) @definition.type
(constructor_declaration name: (identifier) @name) @definition.constructor
(method_invocation name: (identifier) @name) @reference.call
(object_creation_expression type: (type_identifier) @name) @reference.call
(object_creation_expression type: (generic_type (type_identifier) @name)) @reference.call
`,
	"c": `
(function_definition
  declarator: (function_declarator declarator: (identifier) @name)) @definition.function
(function_definition
  declarator: (pointer_declarator
    declarator: (function_declarator declarator: (identifier) @name))) @definition.function
(function_definition
  declarator: (pointer_declarator
    declarator: (pointer_declarator
      declarator: (function_declarator declarator: (identifier) @name)))) @definition.function
(struct_specifier name: (type_identifier) @name) @definition.type
(union_specifier name: (type_identifier) @name) @definition.type
(enum_specifier name: (type_identifier) @name) @definition.type
(type_definition declarator: (type_identifier) @name) @definition.type
(declaration
  (type_qualifier) @_qual
  declarator: (init_declarator declarator: (identifier) @name)
  (#eq? @_qual "const")) @definition.constant
(call_expression
  function: (identifier) @name) @reference.call
(call_expression
  function: (field_expression
    field: (field_identifier) @name)) @reference.call
`,
	"c_sharp": `
(method_declaration name: (identifier) @name) @definition.method
(class_declaration name: (identifier) @name) @definition.class
(interface_declaration name: (identifier) @name) @definition.interface
(enum_declaration name: (identifier) @name) @definition.type
(constructor_declaration name: (identifier) @name) @definition.constructor
(invocation_expression
  function: (identifier) @name) @reference.call
(invocation_expression
  function: (member_access_expression
    name: (identifier) @name)) @reference.call
(object_creation_expression
  type: (identifier) @name) @reference.call
(object_creation_expression
  type: (generic_name (identifier) @name)) @reference.call
(object_creation_expression
  type: (qualified_name name: (identifier) @name)) @reference.call
(invocation_expression function: (generic_name (identifier) @name)) @reference.call
(invocation_expression
  function: (member_access_expression
    name: (generic_name (identifier) @name))) @reference.call
(invocation_expression
  function: (conditional_access_expression
    (member_binding_expression name: (identifier) @name))) @reference.call
`,
	"cpp": `
(function_definition declarator: (function_declarator declarator: [(identifier) (field_identifier) (destructor_name)] @name)) @definition.function
(function_definition declarator: (function_declarator declarator: (qualified_identifier name: [(identifier) (field_identifier) (destructor_name)] @name))) @definition.function
(function_definition declarator: (function_declarator declarator: (qualified_identifier name: (qualified_identifier name: [(identifier) (field_identifier) (destructor_name)] @name)))) @definition.function
(function_definition declarator: (function_declarator declarator: (qualified_identifier name: (qualified_identifier name: (qualified_identifier name: [(identifier) (field_identifier) (destructor_name)] @name))))) @definition.function
(function_definition declarator: (pointer_declarator declarator: (function_declarator declarator: [(identifier) (field_identifier) (destructor_name)] @name))) @definition.function
(function_definition declarator: (pointer_declarator declarator: (function_declarator declarator: (qualified_identifier name: [(identifier) (field_identifier) (destructor_name)] @name)))) @definition.function
(function_definition declarator: (pointer_declarator declarator: (function_declarator declarator: (qualified_identifier name: (qualified_identifier name: [(identifier) (field_identifier) (destructor_name)] @name))))) @definition.function
(function_definition declarator: (pointer_declarator declarator: (function_declarator declarator: (qualified_identifier name: (qualified_identifier name: (qualified_identifier name: [(identifier) (field_identifier) (destructor_name)] @name)))))) @definition.function
(function_definition declarator: (pointer_declarator declarator: (pointer_declarator declarator: (function_declarator declarator: [(identifier) (field_identifier) (destructor_name)] @name)))) @definition.function
(function_definition declarator: (pointer_declarator declarator: (pointer_declarator declarator: (function_declarator declarator: (qualified_identifier name: [(identifier) (field_identifier) (destructor_name)] @name))))) @definition.function
(function_definition declarator: (pointer_declarator declarator: (pointer_declarator declarator: (function_declarator declarator: (qualified_identifier name: (qualified_identifier name: [(identifier) (field_identifier) (destructor_name)] @name)))))) @definition.function
(function_definition declarator: (pointer_declarator declarator: (pointer_declarator declarator: (function_declarator declarator: (qualified_identifier name: (qualified_identifier name: (qualified_identifier name: [(identifier) (field_identifier) (destructor_name)] @name))))))) @definition.function
(function_definition declarator: (reference_declarator (function_declarator declarator: [(identifier) (field_identifier) (destructor_name)] @name))) @definition.function
(function_definition declarator: (reference_declarator (function_declarator declarator: (qualified_identifier name: [(identifier) (field_identifier) (destructor_name)] @name)))) @definition.function
(function_definition declarator: (reference_declarator (function_declarator declarator: (qualified_identifier name: (qualified_identifier name: [(identifier) (field_identifier) (destructor_name)] @name))))) @definition.function
(function_definition declarator: (reference_declarator (function_declarator declarator: (qualified_identifier name: (qualified_identifier name: (qualified_identifier name: [(identifier) (field_identifier) (destructor_name)] @name)))))) @definition.function
(class_specifier name: (type_identifier) @name) @definition.class
(struct_specifier name: (type_identifier) @name) @definition.type
(union_specifier name: (type_identifier) @name) @definition.type
(enum_specifier name: (type_identifier) @name) @definition.type
(namespace_definition name: (namespace_identifier) @name) @definition.module
(alias_declaration name: (type_identifier) @name) @definition.type
(declaration
  (type_qualifier) @_qual
  declarator: (init_declarator declarator: (identifier) @name)
  (#eq? @_qual "const")) @definition.constant
(call_expression
  function: (identifier) @name) @reference.call
(call_expression
  function: (field_expression
    field: (field_identifier) @name)) @reference.call
(call_expression
  function: (qualified_identifier
    name: (identifier) @name)) @reference.call
(call_expression function: (template_function name: (identifier) @name)) @reference.call
(call_expression
  function: (qualified_identifier
    name: (template_function name: (identifier) @name))) @reference.call
(call_expression
  function: (field_expression
    field: (template_method name: (field_identifier) @name))) @reference.call
(call_expression
  function: (field_expression
    field: (dependent_name
      (template_method name: (field_identifier) @name)))) @reference.call
(new_expression type: (type_identifier) @name) @reference.call
(new_expression type: (qualified_identifier name: (type_identifier) @name)) @reference.call
(new_expression type: (template_type name: (type_identifier) @name)) @reference.call
`,
	"dart": `
(class_definition name: (identifier) @name) @definition.class
(enum_declaration name: (identifier) @name) @definition.type
(enum_constant name: (identifier) @name) @definition.enum_member
(mixin_declaration (identifier) @name) @definition.mixin
(function_signature name: (identifier) @name) @definition.function
(constructor_signature name: (identifier) @name) @definition.constructor
(getter_signature name: (identifier) @name) @definition.method
(_ (identifier) @name . (selector (argument_part))) @reference.call
(_ (selector (unconditional_assignable_selector (identifier) @name)) . (selector (argument_part))) @reference.call
(new_expression (type_identifier) @name . (arguments)) @reference.call
(new_expression (identifier) @name . (arguments)) @reference.call
`,
	"hack": `
(function_declaration name: (identifier) @name) @definition.function
(method_declaration name: (identifier) @name) @definition.method
(class_declaration name: (identifier) @name) @definition.class
(interface_declaration name: (identifier) @name) @definition.interface
(enum_declaration name: (identifier) @name) @definition.type
(call_expression (qualified_identifier (identifier) @name .)) @reference.call
(call_expression (selection_expression (qualified_identifier (identifier) @name .))) @reference.call
(call_expression (scoped_identifier (identifier) @name .)) @reference.call
(new_expression (qualified_identifier (identifier) @name .)) @reference.call
`,
	"move": `
(function_declaration name: (identifier) @name) @definition.function
(enum_declaration name: (identifier) @name) @definition.type
(call_expression (name_access_chain (identifier) @name .)) @reference.call
(dot_expression (identifier) @name . (arg_list)) @reference.call
`,
	"go": `
(function_declaration name: (identifier) @name) @definition.function
(method_declaration name: (field_identifier) @name) @definition.method
(type_declaration
  (type_spec name: (type_identifier) @name)) @definition.type
(const_spec name: (identifier) @name) @definition.constant
(var_spec name: (identifier) @name) @definition.variable
(call_expression
  function: (identifier) @name) @reference.call
(call_expression
  function: (selector_expression
    field: (field_identifier) @name)) @reference.call
`,
	"java": `
(method_declaration name: (identifier) @name) @definition.method
(class_declaration name: (identifier) @name) @definition.class
(interface_declaration name: (identifier) @name) @definition.interface
(enum_declaration name: (identifier) @name) @definition.type
(constructor_declaration name: (identifier) @name) @definition.constructor
(method_invocation name: (identifier) @name) @reference.call
(object_creation_expression type: (type_identifier) @name) @reference.call
(object_creation_expression type: (generic_type (type_identifier) @name)) @reference.call
(object_creation_expression type: (scoped_type_identifier (type_identifier) @name .)) @reference.call
`,
	"javascript": `
(function_declaration name: (identifier) @name) @definition.function
(generator_function_declaration name: (identifier) @name) @definition.function
(class_declaration name: (identifier) @name) @definition.class
(method_definition name: (property_identifier) @name) @definition.method
(call_expression
  function: (identifier) @name) @reference.call
(call_expression
  function: (member_expression
    property: (property_identifier) @name)) @reference.call
(new_expression constructor: (identifier) @name) @reference.call
(new_expression
  constructor: (member_expression
    property: (property_identifier) @name)) @reference.call
(call_expression function: (super) @name) @reference.call
(call_expression
  function: (member_expression
    property: (private_property_identifier) @name)) @reference.call
`,
	"kotlin": `
(class_declaration "interface" (type_identifier) @name) @definition.interface
(class_declaration (type_identifier) @name (enum_class_body)) @definition.enum
(class_declaration "class" (type_identifier) @name (class_body)) @definition.class
(object_declaration (type_identifier) @name) @definition.object
(function_declaration (simple_identifier) @name) @definition.function
(enum_entry (simple_identifier) @name) @definition.enum_member
(type_alias (type_identifier) @name) @definition.type
(call_expression (simple_identifier) @name) @reference.call
(call_expression
  (navigation_expression
    (navigation_suffix (simple_identifier) @name))) @reference.call
`,
	"lua": `
(function_declaration name: (identifier) @name) @definition.function
(function_declaration name: (dot_index_expression field: (identifier) @name)) @definition.method
(function_declaration name: (method_index_expression method: (identifier) @name)) @definition.method
(function_call name: (identifier) @name) @reference.call
(function_call name: (dot_index_expression field: (identifier) @name)) @reference.call
(function_call name: (method_index_expression method: (identifier) @name)) @reference.call
`,
	"python": `
(function_definition name: (identifier) @name) @definition.function
(class_definition name: (identifier) @name) @definition.class
(call function: (identifier) @name) @reference.call
(call function: (attribute attribute: (identifier) @name)) @reference.call
`,
	"rust": `
(function_item name: (identifier) @name) @definition.function
(function_signature_item name: (identifier) @name) @definition.function
(struct_item name: (type_identifier) @name) @definition.type
(enum_item name: (type_identifier) @name) @definition.type
(trait_item name: (type_identifier) @name) @definition.type
(call_expression function: (identifier) @name) @reference.call
(call_expression function: (field_expression field: (field_identifier) @name)) @reference.call
(call_expression function: (scoped_identifier name: (identifier) @name)) @reference.call
(call_expression function: (generic_function function: (identifier) @name)) @reference.call
(call_expression function: (generic_function function: (field_expression field: (field_identifier) @name))) @reference.call
(call_expression function: (generic_function function: (scoped_identifier name: (identifier) @name))) @reference.call
`,
	"scala": `
(trait_definition name: (identifier) @name) @definition.interface
(class_definition name: (identifier) @name) @definition.class
(object_definition name: (identifier) @name) @definition.object
(enum_definition name: (identifier) @name) @definition.enum
(function_declaration name: (identifier) @name) @definition.function
(function_definition name: (identifier) @name) @definition.function
(simple_enum_case (identifier) @name) @definition.enum_member
(call_expression function: (identifier) @name) @reference.call
(call_expression function: (field_expression field: (identifier) @name)) @reference.call
(call_expression function: (generic_function function: (identifier) @name)) @reference.call
(call_expression
  function: (generic_function
    function: (field_expression field: (identifier) @name))) @reference.call
(instance_expression (type_identifier) @name) @reference.call
(instance_expression (generic_type (type_identifier) @name)) @reference.call
`,
	"solidity": `
(contract_declaration name: (identifier) @name) @definition.class
(interface_declaration name: (identifier) @name) @definition.interface
(library_declaration name: (identifier) @name) @definition.class
(struct_declaration name: (identifier) @name) @definition.type
(enum_declaration name: (identifier) @name) @definition.type
(function_definition name: (identifier) @name) @definition.function
(modifier_definition name: (identifier) @name) @definition.method
(event_definition name: (identifier) @name) @definition.event
(call_expression (expression (identifier) @name)) @reference.call
(call_expression (expression (member_expression (identifier) @name .))) @reference.call
(call_expression
  (expression (new_expression (type_name (user_defined_type (identifier) @name .))))) @reference.call
(call_expression
  (expression (struct_expression (expression (identifier) @name)))) @reference.call
(call_expression
  (expression
    (struct_expression
      (expression (member_expression (identifier) @name .))))) @reference.call
`,
	"typescript": `
(function_declaration name: (identifier) @name) @definition.function
(generator_function_declaration name: (identifier) @name) @definition.function
(class_declaration name: (type_identifier) @name) @definition.class
(method_definition name: (property_identifier) @name) @definition.method
(type_alias_declaration name: (type_identifier) @name) @definition.type
(interface_declaration name: (type_identifier) @name) @definition.interface
(enum_declaration name: (identifier) @name) @definition.type
(lexical_declaration
  "const"
  (variable_declarator name: (identifier) @name)) @definition.constant
(call_expression
  function: (identifier) @name) @reference.call
(call_expression
  function: (member_expression
    property: (property_identifier) @name)) @reference.call
(new_expression constructor: (identifier) @name) @reference.call
(new_expression
  constructor: (member_expression
    property: (property_identifier) @name)) @reference.call
(call_expression function: (super) @name) @reference.call
(call_expression
  function: (member_expression
    property: (private_property_identifier) @name)) @reference.call
(call_expression function: (non_null_expression (identifier) @name)) @reference.call
(call_expression
  function: (non_null_expression
    (member_expression
      property: (property_identifier) @name))) @reference.call
`,
	"tsx": `
(function_declaration name: (identifier) @name) @definition.function
(generator_function_declaration name: (identifier) @name) @definition.function
(class_declaration name: (type_identifier) @name) @definition.class
(method_definition name: (property_identifier) @name) @definition.method
(type_alias_declaration name: (type_identifier) @name) @definition.type
(interface_declaration name: (type_identifier) @name) @definition.interface
(enum_declaration name: (identifier) @name) @definition.type
(lexical_declaration
  "const"
  (variable_declarator name: (identifier) @name)) @definition.constant
(call_expression
  function: (identifier) @name) @reference.call
(call_expression
  function: (member_expression
    property: (property_identifier) @name)) @reference.call
(new_expression constructor: (identifier) @name) @reference.call
(new_expression
  constructor: (member_expression
    property: (property_identifier) @name)) @reference.call
(call_expression function: (super) @name) @reference.call
(call_expression
  function: (member_expression
    property: (private_property_identifier) @name)) @reference.call
(call_expression function: (non_null_expression (identifier) @name)) @reference.call
(call_expression
  function: (non_null_expression
    (member_expression
      property: (property_identifier) @name))) @reference.call
`,
	"swift": `
(function_declaration name: (simple_identifier) @name) @definition.function
(protocol_function_declaration name: (simple_identifier) @name) @definition.method
(class_declaration declaration_kind: ["class" "actor"] name: (type_identifier) @name) @definition.class
(class_declaration declaration_kind: ["struct" "enum"] name: (type_identifier) @name) @definition.type
(protocol_declaration name: (type_identifier) @name) @definition.interface
(typealias_declaration name: (type_identifier) @name) @definition.type
(call_expression (simple_identifier) @name) @reference.call
(call_expression
  (navigation_expression
    (navigation_suffix (simple_identifier) @name))) @reference.call
`,
	"ruby": `
(class name: (constant) @name) @definition.class
(module name: (constant) @name) @definition.module
(method name: (identifier) @name) @definition.method
(singleton_method name: (identifier) @name) @definition.method
(call method: (identifier) @name) @reference.call
(call method: (super) @name) @reference.call
`,
	"elixir": `
(call
  target: (identifier) @_def
  (arguments (alias) @name)
  (#match? @_def "^(defmodule|defprotocol|defimpl)$")) @definition.module
(call
  target: (identifier) @_def
  (arguments (call target: (identifier) @name))
  (#match? @_def "^(def|defp|defmacro|defmacrop|defguard|defguardp)$")) @definition.function
(call
  target: (identifier) @_def
  (arguments (binary_operator left: (call target: (identifier) @name)))
  (#match? @_def "^(def|defp|defmacro|defmacrop|defguard|defguardp)$")) @definition.function
(call
  target: (identifier) @_def
  (arguments (identifier) @name)
  (#match? @_def "^(def|defp|defmacro|defmacrop|defguard|defguardp)$")) @definition.function
(call
  target: (identifier) @name) @reference.call
(call
  target: (dot right: (identifier) @name)) @reference.call
`,
	"julia": `
(function_definition (signature (call_expression (identifier) @name))) @definition.function
(function_definition (signature (where_expression (call_expression (identifier) @name)))) @definition.function
(function_definition (signature (typed_expression (call_expression (identifier) @name)))) @definition.function
(function_definition (signature (where_expression (typed_expression (call_expression (identifier) @name))))) @definition.function
(assignment (call_expression . (identifier) @name) . (operator)) @definition.function
(assignment (where_expression (call_expression . (identifier) @name)) . (operator)) @definition.function
(assignment (typed_expression (call_expression . (identifier) @name)) . (operator)) @definition.function
(struct_definition (type_head (identifier) @name)) @definition.type
(call_expression . (identifier) @name) @reference.call
(call_expression . (field_expression (_) . (identifier) @name .)) @reference.call
(call_expression . (parametrized_type_expression . (identifier) @name)) @reference.call
`,
	"cairo": `
(function_item (function name: (identifier) @name)) @definition.function
(struct_item name: (type_identifier) @name) @definition.type
(enum_item name: (type_identifier) @name) @definition.type
(trait_item name: (type_identifier) @name) @definition.interface
(mod_item name: (identifier) @name) @definition.module
(type_item name: (type_identifier) @name) @definition.type
(call_expression function: (identifier) @name) @reference.call
(call_expression function: (scoped_identifier name: (identifier) @name)) @reference.call
(call_expression function: (field_expression field: (field_identifier) @name)) @reference.call
(call_expression function: (generic_function . (identifier) @name)) @reference.call
(call_expression
  function: (generic_function . (scoped_identifier name: (identifier) @name))) @reference.call
(call_expression
  function: (generic_function . (field_expression field: (field_identifier) @name))) @reference.call
`,
	"r": `
(binary_operator
  lhs: (identifier) @name
  rhs: (function_definition)) @definition.function
(call function: (identifier) @name) @reference.call
(call function: (namespace_operator rhs: (identifier) @name)) @reference.call
(call function: (extract_operator rhs: (identifier) @name)) @reference.call
`,
}
