package gtsqueries

// generalTagsQueries supplies declaration captures for general-purpose languages.
var generalTagsQueries = map[string]string{
	// --- General purpose ---
	"apex": `
(method_declaration name: (identifier) @name) @definition.method
(class_declaration name: (identifier) @name) @definition.class
(interface_declaration name: (identifier) @name) @definition.interface
(enum_declaration name: (identifier) @name) @definition.type
(constructor_declaration name: (identifier) @name) @definition.constructor
`,
	"c": `
(function_definition
  declarator: (function_declarator declarator: (identifier) @name)) @definition.function
(struct_specifier name: (type_identifier) @name body: (_)) @definition.type
(union_specifier name: (type_identifier) @name body: (_)) @definition.type
(enum_specifier name: (type_identifier) @name body: (_)) @definition.type
(type_definition declarator: (type_identifier) @name) @definition.type
(declaration
  (type_qualifier) @_qual
  declarator: (init_declarator declarator: (identifier) @name)
  (#eq? @_qual "const")) @definition.constant
(preproc_function_def name: (identifier) @name) @definition.macro
`,
	"c_sharp": `
; Recovery can leave a declaration without its field names.
(method_declaration (identifier) @name . [(type_parameter_list) (parameter_list)]) @definition.method
(class_declaration (identifier) @name) @definition.class
(interface_declaration (identifier) @name) @definition.interface
(enum_declaration (identifier) @name) @definition.type
(constructor_declaration (identifier) @name) @definition.constructor
`,
	"cpp": `
(function_definition
  declarator: (function_declarator
    declarator: [(identifier) (field_identifier)] @name)) @definition.function
(class_specifier name: (type_identifier) @name body: (_)) @definition.class
(struct_specifier name: (type_identifier) @name body: (_)) @definition.type
(union_specifier name: (type_identifier) @name body: (_)) @definition.type
(enum_specifier name: (type_identifier) @name body: (_)) @definition.type
(namespace_definition name: (namespace_identifier) @name) @definition.module
(alias_declaration name: (type_identifier) @name) @definition.type
(declaration
  (type_qualifier) @_qual
  declarator: (init_declarator declarator: (identifier) @name)
  (#eq? @_qual "const")) @definition.constant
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
`,
	"hack": `
(function_declaration name: (identifier) @name) @definition.function
(method_declaration name: (identifier) @name) @definition.method
(class_declaration name: (identifier) @name) @definition.class
(interface_declaration name: (identifier) @name) @definition.interface
(enum_declaration name: (identifier) @name) @definition.type
`,
	"move": `
(function_declaration name: (identifier) @name) @definition.function
(enum_declaration name: (identifier) @name) @definition.type
`,
	"go": `
(function_declaration name: (identifier) @name) @definition.function
(method_declaration name: (field_identifier) @name) @definition.method
(type_declaration
  (type_spec name: (type_identifier) @name)) @definition.type
(const_spec name: (identifier) @name) @definition.constant
(var_spec name: (identifier) @name) @definition.variable
`,
	"java": `
(method_declaration name: (identifier) @name) @definition.method
(class_declaration name: (identifier) @name) @definition.class
(interface_declaration name: (identifier) @name) @definition.interface
(enum_declaration name: (identifier) @name) @definition.type
(constructor_declaration name: (identifier) @name) @definition.constructor
`,
	"javascript": `
(function_declaration name: (identifier) @name) @definition.function
(generator_function_declaration name: (identifier) @name) @definition.function
(class_declaration name: (identifier) @name) @definition.class
(method_definition name: (property_identifier) @name) @definition.method
(lexical_declaration
  "const"
  (variable_declarator name: (identifier) @name)) @definition.constant
`,
	"kotlin": `
(class_declaration "interface" (type_identifier) @name) @definition.interface
(class_declaration (type_identifier) @name (enum_class_body)) @definition.enum
(class_declaration "class" (type_identifier) @name (class_body)) @definition.class
(object_declaration (type_identifier) @name) @definition.object
(function_declaration (simple_identifier) @name) @definition.function
(enum_entry (simple_identifier) @name) @definition.enum_member
(type_alias (type_identifier) @name) @definition.type
`,
	"lua": `
(function_declaration name: (identifier) @name) @definition.function
(function_declaration name: (dot_index_expression field: (identifier) @name)) @definition.method
(function_declaration name: (method_index_expression method: (identifier) @name)) @definition.method
`,
	"python": `
(function_definition name: (identifier) @name) @definition.function
(class_definition name: (identifier) @name) @definition.class
`,
	"rust": `
(function_item name: (identifier) @name) @definition.function
(function_signature_item name: (identifier) @name) @definition.function
(struct_item name: (type_identifier) @name) @definition.type
(enum_item name: (type_identifier) @name) @definition.type
(trait_item name: (type_identifier) @name) @definition.type
(const_item name: (identifier) @name) @definition.constant
(macro_definition name: (identifier) @name) @definition.macro
`,
	"scala": `
(trait_definition name: (identifier) @name) @definition.interface
(class_definition name: (identifier) @name) @definition.class
(object_definition name: (identifier) @name) @definition.object
(enum_definition name: (identifier) @name) @definition.enum
(function_declaration name: (identifier) @name) @definition.function
(function_definition name: (identifier) @name) @definition.function
(simple_enum_case (identifier) @name) @definition.enum_member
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
`,
	"swift": `
(function_declaration name: (simple_identifier) @name) @definition.function
(protocol_function_declaration name: (simple_identifier) @name) @definition.method
(class_declaration declaration_kind: ["class" "actor"] name: (type_identifier) @name) @definition.class
(class_declaration declaration_kind: ["struct" "enum"] name: (type_identifier) @name) @definition.type
(protocol_declaration name: (type_identifier) @name) @definition.interface
(typealias_declaration name: (type_identifier) @name) @definition.type
`,
	"ruby": `
(class name: (constant) @name) @definition.class
(module name: (constant) @name) @definition.module
(method name: (identifier) @name) @definition.method
(singleton_method name: (identifier) @name) @definition.method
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
  (arguments (identifier) @name)
  (#match? @_def "^(def|defp|defmacro|defmacrop|defguard|defguardp)$")) @definition.function
(call
  target: (identifier) @_def
  (arguments (binary_operator
    left: [(call target: (identifier) @name) (identifier) @name]
    operator: "when"))
  (#match? @_def "^(def|defp|defmacro|defmacrop|defguard|defguardp)$")) @definition.function
`,
	"julia": `
(function_definition (signature (call_expression (identifier) @name))) @definition.function
(assignment (call_expression . (identifier) @name) . (operator)) @definition.function
(struct_definition (type_head (identifier) @name)) @definition.type
(macro_definition (signature (call_expression . (identifier) @name))) @definition.macro
`,
	"cairo": `
(function_item (function name: (identifier) @name)) @definition.function
(struct_item name: (type_identifier) @name) @definition.type
(enum_item name: (type_identifier) @name) @definition.type
(trait_item name: (type_identifier) @name) @definition.interface
(mod_item name: (identifier) @name) @definition.module
(type_item name: (type_identifier) @name) @definition.type
`,
	"r": `
(binary_operator
  lhs: (identifier) @name
  operator: ["<-" "<<-" "="]
  rhs: (function_definition)) @definition.function
`,
}
