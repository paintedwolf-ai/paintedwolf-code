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

export function findFunction(root: ts.Node, name: string): ts.Node | undefined {
  let found: ts.Node | undefined;
  visit(root, (node) => {
    if (found) return false;
    if (ts.isFunctionDeclaration(node) && node.name?.text === name) {
      found = node;
      return false;
    }
    if (
      ts.isVariableDeclaration(node) &&
      ts.isIdentifier(node.name) &&
      node.name.text === name &&
      node.initializer &&
      (ts.isArrowFunction(node.initializer) || ts.isFunctionExpression(node.initializer))
    ) {
      found = node.initializer;
      return false;
    }
  });
  return found;
}

export function findPropertyAssignments(root: ts.Node, propName: string): ts.PropertyAssignment[] {
  const out: ts.PropertyAssignment[] = [];
  visit(root, (node) => {
    if (!ts.isPropertyAssignment(node)) return;
    if (
      (ts.isIdentifier(node.name) || ts.isStringLiteral(node.name)) &&
      node.name.text === propName
    ) {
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

export function findJsxSubtreesWithAttr(
  root: ts.Node,
  attrName: string,
  stringValue: string,
): ts.JsxElement[] {
  const out: ts.JsxElement[] = [];
  visit(root, (node) => {
    if (!ts.isJsxElement(node)) return;
    const attr = getJsxAttribute(node.openingElement, attrName);
    if (attr?.initializer && ts.isStringLiteral(attr.initializer) && attr.initializer.text === stringValue) {
      out.push(node);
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

export function hasAwaitCall(root: ts.Node, name: string): boolean {
  let found = false;
  visit(root, (node) => {
    if (found) return false;
    if (ts.isAwaitExpression(node) && ts.isCallExpression(node.expression)) {
      const full = calleeName(node.expression.expression);
      const tail = calleeTailName(node.expression.expression);
      if (full === name || tail === name) {
        found = true;
        return false;
      }
    }
  });
  return found;
}

export function isBinaryComparison(
  expr: ts.Expression | undefined,
  operator: ts.SyntaxKind,
  rhsLiteral: string,
): ts.Expression | null {
  if (!expr || !ts.isBinaryExpression(expr)) return null;
  if (expr.operatorToken.kind !== operator) return null;
  if (ts.isStringLiteral(expr.right) && expr.right.text === rhsLiteral) {
    return expr.left;
  }
  return null;
}

export function unwrapArrowBodyExpression(expr: ts.Expression | undefined): ts.Expression | undefined {
  if (!expr || !ts.isArrowFunction(expr)) return undefined;
  if (!ts.isBlock(expr.body)) return expr.body;
  const ret = expr.body.statements.find(ts.isReturnStatement);
  return ret?.expression;
}
