import * as ts from "typescript";
import { describe, expect, it } from "vitest";
import {
  denSourceRoot,
  loadTypeScriptCorpus,
  requireNonEmpty,
  type TypeScriptSourceFile,
} from "./source-corpus.ts";
import { VITEST_REPOSITORY_SCAN_TIMEOUT_MS } from "./vitest-timeouts.ts";

const EXEMPTIONS: ReadonlyMap<string, string> = new Map([
  [
    "lycaon-den/src/chat/transcript/projection/draft-model.ts:isCoordinatorIntermediateStep",
    "awaiting #3671 to replace tool_calls emptiness check with DraftStatus step",
  ],
]);

function propertyNameText(name: ts.PropertyName): string | undefined {
  if (ts.isIdentifier(name) || ts.isStringLiteral(name)) {
    return name.text;
  }
  return undefined;
}

// Derive optional payload keys directly from components["schemas"]["Message"]
// in the generated OpenAPI types file.
function deriveMessagePayloadKeys(typesFile: TypeScriptSourceFile): Set<string> {
  const schemasMap = new Map<string, ts.TypeNode>();
  let messageType: ts.TypeLiteralNode | undefined;

  function findComponents(node: ts.Node): void {
    if (ts.isInterfaceDeclaration(node) && node.name.text === "components") {
      for (const member of node.members) {
        if (
          ts.isPropertySignature(member) &&
          propertyNameText(member.name) === "schemas" &&
          member.type &&
          ts.isTypeLiteralNode(member.type)
        ) {
          for (const schema of member.type.members) {
            if (!ts.isPropertySignature(schema) || !schema.type) continue;
            const name = propertyNameText(schema.name);
            if (!name) continue;
            schemasMap.set(name, schema.type);
            if (name === "Message" && ts.isTypeLiteralNode(schema.type)) {
              messageType = schema.type;
            }
          }
        }
      }
      return;
    }
    ts.forEachChild(node, findComponents);
  }
  findComponents(typesFile.ast);

  if (!messageType) {
    throw new Error("components.schemas.Message not found in src/api/types.ts");
  }

  let hasKind = false;
  const payloadKeys = new Set<string>();
  for (const member of messageType.members) {
    if (!ts.isPropertySignature(member) || !member.type) continue;
    const key = propertyNameText(member.name);
    if (!key) continue;
    if (key === "kind") {
      hasKind = true;
      continue;
    }
    if (!member.questionToken) continue;
    if (isPayloadTypeNode(member.type, schemasMap)) {
      payloadKeys.add(key);
    }
  }

  if (!hasKind) {
    throw new Error("components.schemas.Message has no kind property");
  }
  return payloadKeys;
}

function isPayloadTypeNode(
  typeNode: ts.TypeNode,
  schemasMap: ReadonlyMap<string, ts.TypeNode>,
): boolean {
  if (ts.isArrayTypeNode(typeNode)) {
    return true;
  }
  if (ts.isTypeLiteralNode(typeNode)) {
    return true;
  }
  if (
    ts.isIndexedAccessTypeNode(typeNode) &&
    ts.isLiteralTypeNode(typeNode.indexType) &&
    ts.isStringLiteral(typeNode.indexType.literal)
  ) {
    const referenced = schemasMap.get(typeNode.indexType.literal.text);
    return referenced !== undefined && ts.isTypeLiteralNode(referenced);
  }
  return false;
}

function isFunctionLike(node: ts.Node): node is ts.FunctionLikeDeclaration {
  return (
    ts.isFunctionDeclaration(node) ||
    ts.isFunctionExpression(node) ||
    ts.isArrowFunction(node) ||
    ts.isMethodDeclaration(node) ||
    ts.isGetAccessorDeclaration(node)
  );
}

function functionName(node: ts.FunctionLikeDeclaration): string {
  if (node.name && ts.isIdentifier(node.name)) {
    return node.name.text;
  }
  const parent = node.parent;
  if (ts.isVariableDeclaration(parent) && ts.isIdentifier(parent.name)) {
    return parent.name.text;
  }
  if (ts.isPropertyAssignment(parent) && ts.isIdentifier(parent.name)) {
    return parent.name.text;
  }
  return "<anonymous>";
}

function isClassifierReturnType(fn: ts.FunctionLikeDeclaration): boolean {
  if (fn.type) {
    if (fn.type.kind === ts.SyntaxKind.BooleanKeyword) return true;
    if (fn.type.kind === ts.SyntaxKind.VoidKeyword) return false;
    if (ts.isTypePredicateNode(fn.type)) return true;
    if (ts.isTypeReferenceNode(fn.type) && ts.isIdentifier(fn.type.typeName)) {
      const name = fn.type.typeName.text;
      if (name === "JSX" || name === "Element" || name === "Promise") {
        return false;
      }
      return /(?:Kind|Type|Status|Role|Category|Class|Mode|Visibility|Group|Presentation)$/.test(
        name,
      );
    }
    if (ts.isUnionTypeNode(fn.type)) {
      return fn.type.types.every(
        (t) =>
          (ts.isLiteralTypeNode(t) &&
            (ts.isStringLiteral(t.literal) ||
              t.literal.kind === ts.SyntaxKind.NullKeyword ||
              t.literal.kind === ts.SyntaxKind.TrueKeyword ||
              t.literal.kind === ts.SyntaxKind.FalseKeyword)) ||
          t.kind === ts.SyntaxKind.UndefinedKeyword ||
          t.kind === ts.SyntaxKind.BooleanKeyword,
      );
    }
    return false;
  }
  // Without an explicit return annotation, inspect direct return expressions.
  if (!fn.body) return false;
  if (!ts.isBlock(fn.body)) {
    return isClassifierExpr(fn.body);
  }
  let sawReturn = false;
  let allClassifier = true;
  function visit(node: ts.Node): void {
    if (node !== fn.body && isFunctionLike(node)) return;
    if (ts.isReturnStatement(node)) {
      sawReturn = true;
      if (!node.expression || !isClassifierExpr(node.expression)) {
        allClassifier = false;
      }
    }
    ts.forEachChild(node, visit);
  }
  visit(fn.body);
  return sawReturn && allClassifier;
}

function isClassifierExpr(expr: ts.Expression): boolean {
  if (
    expr.kind === ts.SyntaxKind.TrueKeyword ||
    expr.kind === ts.SyntaxKind.FalseKeyword ||
    ts.isStringLiteralLike(expr)
  ) {
    return true;
  }
  if (
    ts.isPrefixUnaryExpression(expr) &&
    expr.operator === ts.SyntaxKind.ExclamationToken
  ) {
    return true;
  }
  if (ts.isBinaryExpression(expr)) {
    switch (expr.operatorToken.kind) {
      case ts.SyntaxKind.EqualsEqualsEqualsToken:
      case ts.SyntaxKind.ExclamationEqualsEqualsToken:
      case ts.SyntaxKind.EqualsEqualsToken:
      case ts.SyntaxKind.ExclamationEqualsToken:
      case ts.SyntaxKind.AmpersandAmpersandToken:
      case ts.SyntaxKind.BarBarToken:
      case ts.SyntaxKind.GreaterThanToken:
      case ts.SyntaxKind.LessThanToken:
      case ts.SyntaxKind.GreaterThanEqualsToken:
      case ts.SyntaxKind.LessThanEqualsToken:
        return true;
      default:
        return false;
    }
  }
  if (
    ts.isCallExpression(expr) &&
    ts.isIdentifier(expr.expression) &&
    expr.expression.text === "Boolean"
  ) {
    return true;
  }
  return false;
}

function messageParamNames(fn: ts.FunctionLikeDeclaration): Set<string> {
  const names = new Set<string>();
  for (const param of fn.parameters) {
    if (!ts.isIdentifier(param.name)) continue;
    if (param.type) {
      const text = param.type.getText();
      if (/\bMessage\b/.test(text) && !/\bMessage\[\]/.test(text)) {
        names.add(param.name.text);
      }
    } else if (/^(?:msg|message|row|m)$/.test(param.name.text)) {
      names.add(param.name.text);
    }
  }
  return names;
}

function isPresenceTestOfPayload(
  node: ts.Node,
  msgVars: ReadonlySet<string>,
  payloadKeys: ReadonlySet<string>,
): string | undefined {
  if (!ts.isPropertyAccessExpression(node)) return undefined;
  const key = node.name.text;
  if (!payloadKeys.has(key)) return undefined;
  if (!ts.isIdentifier(node.expression) || !msgVars.has(node.expression.text)) {
    return undefined;
  }
  const parent = node.parent;
  if (
    ts.isBinaryExpression(parent) &&
    (parent.operatorToken.kind === ts.SyntaxKind.EqualsEqualsEqualsToken ||
      parent.operatorToken.kind === ts.SyntaxKind.ExclamationEqualsEqualsToken ||
      parent.operatorToken.kind === ts.SyntaxKind.EqualsEqualsToken ||
      parent.operatorToken.kind === ts.SyntaxKind.ExclamationEqualsToken)
  ) {
    const other = parent.left === node ? parent.right : parent.left;
    if (
      other.kind === ts.SyntaxKind.NullKeyword ||
      (ts.isIdentifier(other) && other.text === "undefined")
    ) {
      return key;
    }
  }
  if (
    ts.isPropertyAccessExpression(parent) &&
    parent.expression === node &&
    parent.name.text === "length"
  ) {
    return key;
  }
  if (
    ts.isPrefixUnaryExpression(parent) &&
    parent.operator === ts.SyntaxKind.ExclamationToken
  ) {
    return key;
  }
  if (
    ts.isCallExpression(parent) &&
    ts.isIdentifier(parent.expression) &&
    parent.expression.text === "Boolean"
  ) {
    return key;
  }
  if (ts.isIfStatement(parent) && parent.expression === node) {
    return key;
  }
  if (ts.isConditionalExpression(parent) && parent.condition === node) {
    return key;
  }
  if (
    ts.isBinaryExpression(parent) &&
    (parent.operatorToken.kind === ts.SyntaxKind.AmpersandAmpersandToken ||
      parent.operatorToken.kind === ts.SyntaxKind.BarBarToken)
  ) {
    return key;
  }
  return undefined;
}

function scanFunction(
  file: TypeScriptSourceFile,
  fn: ts.FunctionLikeDeclaration,
  payloadKeys: ReadonlySet<string>,
  violations: string[],
  usedExemptions: Set<string>,
): void {
  const body = fn.body;
  if (!body) return;

  function visitNested(node: ts.Node): void {
    if (node !== body && isFunctionLike(node)) {
      scanFunction(file, node, payloadKeys, violations, usedExemptions);
      return;
    }
    ts.forEachChild(node, visitNested);
  }
  visitNested(body);

  if (!isClassifierReturnType(fn)) return;
  const msgVars = messageParamNames(fn);
  if (msgVars.size === 0) return;

  let readsKind = false;
  const testedPayloads = new Set<string>();

  function inspect(node: ts.Node): void {
    if (node !== body && isFunctionLike(node)) return;
    if (
      ts.isPropertyAccessExpression(node) &&
      node.name.text === "kind" &&
      ts.isIdentifier(node.expression) &&
      msgVars.has(node.expression.text)
    ) {
      readsKind = true;
    }
    const payload = isPresenceTestOfPayload(node, msgVars, payloadKeys);
    if (payload) {
      testedPayloads.add(payload);
    }
    ts.forEachChild(node, inspect);
  }
  inspect(body);

  if (!readsKind || testedPayloads.size === 0) return;

  const key = `lycaon-den/src/${file.rel}:${functionName(fn)}`;
  if (EXEMPTIONS.has(key)) {
    usedExemptions.add(key);
    return;
  }
  const { line } = file.ast.getLineAndCharacterOfPosition(fn.getStart(file.ast));
  const sorted = [...testedPayloads].sort().join(", ");
  violations.push(
    `${key} (line ${line + 1}): classifies using Message.kind together with payload presence (${sorted})`,
  );
}

describe(
  "message kind and payload classifier contract",
  { timeout: VITEST_REPOSITORY_SCAN_TIMEOUT_MS },
  () => {
    it("forbids classifiers that mix Message.kind with optional payload presence", () => {
      const corpus = loadTypeScriptCorpus(denSourceRoot, { excludeTests: true });
      const typesFile = corpus.file("api/types.ts");
      if (!typesFile) {
        throw new Error("missing anchor file lycaon-den/src/api/types.ts");
      }
      const payloadKeys = deriveMessagePayloadKeys(typesFile);
      requireNonEmpty("Message optional payload keys", [...payloadKeys]);

      const files = requireNonEmpty(
        "Den production TypeScript files",
        corpus.select(
          (f) =>
            !f.rel.startsWith("test/") &&
            f.rel !== "api/types.ts" &&
            !f.rel.endsWith(".generated.ts"),
        ),
      );

      const violations: string[] = [];
      const usedExemptions = new Set<string>();
      for (const file of files) {
        function walk(node: ts.Node): void {
          if (isFunctionLike(node)) {
            scanFunction(file, node, payloadKeys, violations, usedExemptions);
            return;
          }
          ts.forEachChild(node, walk);
        }
        walk(file.ast);
      }

      const staleExemptions = [...EXEMPTIONS.keys()].filter(
        (key) => !usedExemptions.has(key),
      );
      expect(staleExemptions, "stale message-classifier exemptions").toEqual([]);
      expect(violations, "message-classifier violations").toEqual([]);
    });
  },
);
