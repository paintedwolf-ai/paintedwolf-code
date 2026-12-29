/** Local binding name to the module it is imported from. */
export function importMap(program) {
  const map = new Map();
  for (const statement of program.body) {
    if (statement.type !== "ImportDeclaration") continue;
    for (const specifier of statement.specifiers) map.set(specifier.local.name, statement.source.value);
  }
  return map;
}

/** Local binding name to `{ source, imported }` for named/default/namespace imports. */
export function importBindingMap(program) {
  const map = new Map();
  for (const statement of program.body) {
    if (statement.type !== "ImportDeclaration") continue;
    const source = statement.source.value;
    for (const specifier of statement.specifiers) {
      if (specifier.type === "ImportSpecifier") {
        const imported = specifier.imported.type === "Identifier" ? specifier.imported.name : specifier.imported.value;
        map.set(specifier.local.name, { source, imported });
      } else if (specifier.type === "ImportDefaultSpecifier") {
        map.set(specifier.local.name, { source, imported: "default" });
      } else if (specifier.type === "ImportNamespaceSpecifier") {
        map.set(specifier.local.name, { source, imported: "*" });
      }
    }
  }
  return map;
}

export function isSolidPrimitive(name, imports) {
  const module = imports.get(name);
  return module === "solid-js" || module === "solid-js/web";
}

/** Visits `node` and its descendants until `visit` returns true. */
export function walk(node, visitorKeys, visit) {
  if (visit(node) === true) return true;
  for (const key of visitorKeys[node.type] ?? []) {
    const child = node[key];
    for (const item of Array.isArray(child) ? child : [child]) {
      if (item && typeof item.type === "string" && walk(item, visitorKeys, visit)) return true;
    }
  }
  return false;
}

export function isFunctionExpression(node) {
  return node.type === "ArrowFunctionExpression" || node.type === "FunctionExpression";
}

export function jsxAttribute(opening, name) {
  return opening.attributes.find((attribute) => attribute.type === "JSXAttribute" && attribute.name.name === name);
}

/**
 * Interprets a boolean JSX attribute statically:
 * - `undefined` when absent
 * - `true` for bare `attr` or `attr={true}`
 * - `false` for `attr={false}`
 * - `"dynamic"` for any other expression value
 */
export function jsxBooleanAttr(opening, name) {
  const attr = jsxAttribute(opening, name);
  if (!attr) return undefined;
  if (attr.value === null) return true;
  if (attr.value.type === "JSXExpressionContainer") {
    const expr = attr.value.expression;
    if (expr.type === "Literal" && typeof expr.value === "boolean") return expr.value;
  }
  return "dynamic";
}

/**
 * Resolves a static property/member key name for identifiers, string literals
 * (computed or non-computed), and static no-expression template literals.
 */
export function staticPropertyName(node, computed) {
  if (!node) return undefined;
  if (!computed && node.type === "Identifier") return node.name;
  if (node.type === "Literal" && typeof node.value === "string") return node.value;
  if (computed && node.type === "TemplateLiteral" && node.expressions.length === 0 && node.quasis.length === 1) {
    return node.quasis[0].value.cooked ?? node.quasis[0].value.raw;
  }
  return undefined;
}

/** Resolves an identifier reference to its ESLint Scope Variable, if bound. */
export function resolveVariable(sourceCode, node, name) {
  let scope = sourceCode.getScope(node);
  while (scope) {
    const variable = scope.set.get(name);
    if (variable) return variable;
    scope = scope.upper;
  }
  return undefined;
}
