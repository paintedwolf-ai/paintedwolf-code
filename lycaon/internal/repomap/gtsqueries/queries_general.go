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
(preproc_def name: (identifier) @name) @definition.constant
(preproc_function_def name: (identifier) @name) @definition.macro
`,
	"c_sharp": `
(method_declaration name: (identifier) @name) @definition.method
(class_declaration (identifier) @name) @definition.class
(interface_declaration (identifier) @name) @definition.interface
(enum_declaration (identifier) @name) @definition.type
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
(namespace_declaration name: (_) @name) @definition.module
(file_scoped_namespace_declaration name: (_) @name) @definition.module
(delegate_declaration name: (identifier) @name) @definition.type
(struct_declaration (identifier) @name) @definition.type
(record_declaration (identifier) @name) @definition.class
(property_declaration name: (identifier) @name) @definition.field
(local_function_statement name: (identifier) @name) @definition.function
(invocation_expression
  function: (generic_name (identifier) @name)) @reference.call
(invocation_expression
  function: (member_access_expression
    name: (generic_name (identifier) @name))) @reference.call
(invocation_expression
  function: (conditional_access_expression
    (member_binding_expression name: (identifier) @name))) @reference.call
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
(preproc_def name: (identifier) @name) @definition.constant
(preproc_function_def name: (identifier) @name) @definition.macro
(namespace_definition name: (nested_namespace_specifier (namespace_identifier) @name)) @definition.module
(type_definition declarator: (type_identifier) @name) @definition.type
(concept_definition name: (identifier) @name) @definition.type
(call_expression
  function: (template_function name: (identifier) @name)) @reference.call
(call_expression
  function: (field_expression field: (template_method name: (field_identifier) @name))) @reference.call
(call_expression
  function: (qualified_identifier
    name: (template_function name: (identifier) @name))) @reference.call
(call_expression
  function: (field_expression
    field: (dependent_name
      (template_method name: (field_identifier) @name)))) @reference.call
(new_expression type: (type_identifier) @name) @reference.call
(new_expression type: (qualified_identifier name: (type_identifier) @name)) @reference.call
(new_expression type: (template_type name: (type_identifier) @name)) @reference.call
(preproc_function_def name: (identifier) @name) @definition.macro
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
(_ (selector (conditional_assignable_selector (identifier) @name)) . (selector (argument_part))) @reference.call
(type_alias . (type_identifier) @name) @definition.type
(setter_signature name: (identifier) @name) @definition.method
(extension_declaration name: (identifier) @name) @definition.type
(extension_type_declaration name: (identifier) @name) @definition.type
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
(namespace_declaration name: (qualified_identifier) @name) @definition.module
(alias_declaration . (identifier) @name) @definition.type
(const_declarator name: (identifier) @name) @definition.constant
(trait_declaration name: (identifier) @name) @definition.type
(call_expression function: (scoped_identifier (identifier) @name .)) @reference.call
(new_expression (qualified_identifier (identifier) @name .)) @reference.call
`,
	"move": `
(function_declaration name: (identifier) @name) @definition.function
(enum_declaration name: (identifier) @name) @definition.type
(call_expression (name_access_chain (identifier) @name .)) @reference.call
(module_declaration name: (module_identity module: (identifier) @name)) @definition.module
(constant_declaration name: (identifier) @name) @definition.constant
(struct_declaration name: (identifier) @name) @definition.type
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
(type_declaration
  (type_alias name: (type_identifier) @name)) @definition.type
(method_elem name: (field_identifier) @name) @definition.method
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
(annotation_type_declaration name: (identifier) @name) @definition.interface
(annotation_type_element_declaration name: (identifier) @name) @definition.method
(record_declaration name: (identifier) @name) @definition.class
(compact_constructor_declaration name: (identifier) @name) @definition.constructor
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
(method_definition name: (private_property_identifier) @name) @definition.method
(variable_declarator name: (identifier) @name value: (class)) @definition.class
(variable_declarator name: (identifier) @name value: [(arrow_function) (function_expression)]) @definition.function
(field_definition property: [(property_identifier) (private_property_identifier)] @name value: [(arrow_function) (function_expression)]) @definition.method
(call_expression
  function: (member_expression
    property: (private_property_identifier) @name)) @reference.call
(new_expression constructor: (identifier) @name) @reference.call
(new_expression constructor: (member_expression property: (property_identifier) @name)) @reference.call
(jsx_opening_element name: (identifier) @name (#match? @name "^[A-Z]")) @reference.call
(jsx_self_closing_element name: (identifier) @name (#match? @name "^[A-Z]")) @reference.call
(call_expression function: (super) @name) @reference.call
`,
	"kotlin": `
(class_declaration "interface" (type_identifier) @name) @definition.interface
(class_declaration (type_identifier) @name (enum_class_body)) @definition.enum
(class_declaration "class" (type_identifier) @name) @definition.class
(object_declaration (type_identifier) @name) @definition.object
(function_declaration (simple_identifier) @name) @definition.function
(enum_entry (simple_identifier) @name) @definition.enum_member
(type_alias (type_identifier) @name) @definition.type
(call_expression (simple_identifier) @name) @reference.call
(call_expression
  (navigation_expression
    (navigation_suffix (simple_identifier) @name))) @reference.call
(source_file (property_declaration (variable_declaration (simple_identifier) @name)) @definition.variable)
`,
	"lua": `
(function_declaration name: (identifier) @name) @definition.function
(function_declaration name: (dot_index_expression field: (identifier) @name)) @definition.method
(function_declaration name: (method_index_expression method: (identifier) @name)) @definition.method
(function_call name: (identifier) @name) @reference.call
(function_call name: (dot_index_expression field: (identifier) @name)) @reference.call
(function_call name: (method_index_expression method: (identifier) @name)) @reference.call
(assignment_statement
  (variable_list name: (identifier) @name)
  (expression_list value: (function_definition))) @definition.function
(assignment_statement
  (variable_list name: (dot_index_expression field: (identifier) @name))
  (expression_list value: (function_definition))) @definition.function
(field name: (identifier) @name value: (function_definition)) @definition.method
`,
	"python": `
(function_definition name: (identifier) @name) @definition.function
(class_definition name: (identifier) @name) @definition.class
(call function: (identifier) @name) @reference.call
(call function: (attribute attribute: (identifier) @name)) @reference.call
(type_alias_statement left: (type (identifier) @name)) @definition.type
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
(mod_item name: (identifier) @name) @definition.module
(const_item name: (identifier) @name) @definition.constant
(static_item name: (identifier) @name) @definition.variable
(type_item name: (type_identifier) @name) @definition.type
(associated_type name: (type_identifier) @name) @definition.type
(union_item name: (type_identifier) @name) @definition.type
(macro_definition name: (identifier) @name) @definition.macro
(call_expression function: (generic_function function: (identifier) @name)) @reference.call
(call_expression function: (generic_function function: (field_expression field: (field_identifier) @name))) @reference.call
(call_expression function: (generic_function function: (scoped_identifier name: (identifier) @name))) @reference.call
(macro_invocation macro: (identifier) @name) @reference.call
(macro_invocation macro: (scoped_identifier name: (identifier) @name)) @reference.call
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
(package_object name: (identifier) @name) @definition.object
(type_definition name: (type_identifier) @name) @definition.type
(compilation_unit [(val_definition pattern: (identifier) @name) (var_definition pattern: (identifier) @name)] @definition.variable)
(template_body [(val_definition pattern: (identifier) @name) (var_definition pattern: (identifier) @name)] @definition.variable)
(call_expression function: (generic_function function: (identifier) @name)) @reference.call
(call_expression function: (generic_function function: (field_expression field: (identifier) @name))) @reference.call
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
(error_declaration name: (identifier) @name) @definition.type
(user_defined_type_definition name: (identifier) @name) @definition.type
(emit_statement name: (expression (identifier) @name)) @reference.call
(call_expression
  (expression (new_expression (type_name (user_defined_type (identifier) @name .))))) @reference.call
(call_expression
  (expression (struct_expression (expression (identifier) @name)))) @reference.call
(call_expression
  (expression
    (struct_expression
      (expression (member_expression (identifier) @name .))))) @reference.call
(emit_statement name: (expression (identifier) @name)) @reference.call
(emit_statement name: (expression (member_expression (identifier) @name .))) @reference.call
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
(internal_module name: (identifier) @name) @definition.module
(method_signature name: (property_identifier) @name) @definition.method
(abstract_class_declaration name: (type_identifier) @name) @definition.class
(abstract_method_signature name: (property_identifier) @name) @definition.method
(method_definition name: (private_property_identifier) @name) @definition.method
(public_field_definition name: [(property_identifier) (private_property_identifier)] @name value: [(arrow_function) (function_expression)]) @definition.method
(ambient_declaration (function_signature name: (identifier) @name)) @definition.function
(call_expression
  function: (member_expression
    property: (private_property_identifier) @name)) @reference.call
(new_expression constructor: (identifier) @name) @reference.call
(new_expression constructor: (member_expression property: (property_identifier) @name)) @reference.call
(call_expression function: (super) @name) @reference.call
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
(internal_module name: (identifier) @name) @definition.module
(method_signature name: (property_identifier) @name) @definition.method
(abstract_class_declaration name: (type_identifier) @name) @definition.class
(abstract_method_signature name: (property_identifier) @name) @definition.method
(method_definition name: (private_property_identifier) @name) @definition.method
(public_field_definition name: [(property_identifier) (private_property_identifier)] @name value: [(arrow_function) (function_expression)]) @definition.method
(ambient_declaration (function_signature name: (identifier) @name)) @definition.function
(call_expression
  function: (member_expression
    property: (private_property_identifier) @name)) @reference.call
(new_expression constructor: (identifier) @name) @reference.call
(new_expression constructor: (member_expression property: (property_identifier) @name)) @reference.call
(jsx_opening_element name: (identifier) @name (#match? @name "^[A-Z]")) @reference.call
(jsx_self_closing_element name: (identifier) @name (#match? @name "^[A-Z]")) @reference.call
(call_expression function: (super) @name) @reference.call
(call_expression function: (non_null_expression (identifier) @name)) @reference.call
(call_expression
  function: (non_null_expression
    (member_expression
      property: (property_identifier) @name))) @reference.call
`,
	"swift": `
(function_declaration name: (simple_identifier) @name) @definition.function
(protocol_function_declaration name: (simple_identifier) @name) @definition.method
(enum_entry name: (simple_identifier) @name) @definition.enum_member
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
(class name: (scope_resolution name: (constant) @name)) @definition.class
(module name: (scope_resolution name: (constant) @name)) @definition.module
(method name: (setter) @name) @definition.method
(assignment left: (constant) @name) @definition.constant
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
  target: (dot right: (identifier) @name)) @reference.call
(call
  target: (identifier) @name) @reference.call
`,
	"julia": `
(function_definition (signature (call_expression (identifier) @name))) @definition.function
(function_definition (signature (where_expression (call_expression (identifier) @name)))) @definition.function
(function_definition (signature (typed_expression (call_expression (identifier) @name)))) @definition.function
(function_definition (signature (where_expression (typed_expression (call_expression (identifier) @name))))) @definition.function
(assignment . (call_expression (identifier) @name)) @definition.function
(assignment . (where_expression (call_expression (identifier) @name))) @definition.function
(assignment . (typed_expression (call_expression (identifier) @name))) @definition.function
(struct_definition (type_head (identifier) @name)) @definition.type
(function_definition (signature (call_expression (field_expression (identifier) @name .)))) @definition.function
(module_definition name: (identifier) @name) @definition.module
(abstract_definition (type_head (identifier) @name)) @definition.type
(abstract_definition (type_head (binary_expression . (identifier) @name))) @definition.type
(primitive_definition (type_head (identifier) @name)) @definition.type
(struct_definition (type_head (parametrized_type_expression . (identifier) @name))) @definition.type
(struct_definition (type_head (binary_expression . (identifier) @name))) @definition.type
(struct_definition (type_head (binary_expression . (parametrized_type_expression . (identifier) @name)))) @definition.type
(const_statement (assignment . (identifier) @name)) @definition.constant
(macro_definition (signature (call_expression . (identifier) @name))) @definition.macro
(macrocall_expression (macro_identifier (identifier) @name)) @reference.call
(call_expression . (identifier) @name) @reference.call
(call_expression . (field_expression (_) . (identifier) @name .)) @reference.call
(call_expression . (parametrized_type_expression . (identifier) @name)) @reference.call
(macro_definition (signature (call_expression . (identifier) @name))) @definition.macro
(macrocall_expression (macro_identifier (identifier) @name)) @reference.call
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
