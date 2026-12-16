import * as ts from "typescript";

export function visit(node: ts.Node, visitor: (node: ts.Node) => boolean | void): void {
  if (visitor(node) === false) return;
  ts.forEachChild(node, (child) => visit(child, visitor));
}

export function calleeName(expr: ts.Expression): string | null {
  if (ts.isIdentifier(expr)) return expr.text;
  if (ts.isPropertyAccessExpression(expr)) {
    const left = calleeName(expr.expression);
    return left ? `${left}.${expr.name.text}` : expr.name.text;
  }
  return null;
}

export function calleeTailName(expr: ts.Expression): string | null {
  if (ts.isIdentifier(expr)) return expr.text;
  if (ts.isPropertyAccessExpression(expr)) return expr.name.text;
  return null;
}

export function findCallExpressions(root: ts.Node, name?: string): ts.CallExpression[] {
  const out: ts.CallExpression[] = [];
  visit(root, (node) => {
    if (!ts.isCallExpression(node)) return;
    if (!name) {
      out.push(node);
      return;
    }
    const full = calleeName(node.expression);
    const tail = calleeTailName(node.expression);
    if (full === name || tail === name) {
      out.push(node);
    }
  });
  return out;
}

export function jsxTagName(el: ts.JsxOpeningLikeElement): string {
  return el.tagName.getText();
}

export function findJsxElements(root: ts.Node, tagName?: string): ts.JsxOpeningLikeElement[] {
  const out: ts.JsxOpeningLikeElement[] = [];
  visit(root, (node) => {
    if (ts.isJsxOpeningElement(node) || ts.isJsxSelfClosingElement(node)) {
      if (!tagName || jsxTagName(node) === tagName) {
        out.push(node);
      }
    }
  });
  return out;
}

export function getJsxAttribute(
  el: ts.JsxOpeningLikeElement,
  attrName: string,
): ts.JsxAttribute | undefined {
  for (const prop of el.attributes.properties) {
    if (ts.isJsxAttribute(prop) && prop.name.getText() === attrName) {
      return prop;
    }
  }
  return undefined;
}

export function jsxAttrExpression(attr: ts.JsxAttribute | undefined): ts.Expression | undefined {
  if (!attr?.initializer || !ts.isJsxExpression(attr.initializer)) return undefined;
  return attr.initializer.expression;
}

export function collectIdentifiers(root: ts.Node): Set<string> {
  const names = new Set<string>();
  visit(root, (node) => {
    if (ts.isIdentifier(node)) names.add(node.text);
  });
  return names;
}
