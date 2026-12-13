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
    "lycaon-den/src/watches/watch-format.ts:formatHostWatchError",
    "deduplicates display prefix when formatting error title and message together",
  ],
  [
    "lycaon-den/src/home/launch/home-outbox.ts:readBlob",
    "routed finding: awaits tagged Rust home-outbox missing-blob command error",
  ],
  [
    "lycaon-den/src/search/search-query-model.ts:formatLintMessage",
    "routed finding: awaits typed empty_query QueryLintError kind instead of message equality",
  ],
]);

const FORBIDDEN_STRING_METHODS = new Set(["includes", "startsWith"]);
const NORMALIZING_STRING_METHODS = new Set([
  "toLowerCase",
  "toUpperCase",
  "trim",
]);

function isFunctionLike(node: ts.Node): node is ts.FunctionLikeDeclaration {
  return (
    ts.isFunctionDeclaration(node) ||
    ts.isFunctionExpression(node) ||
    ts.isArrowFunction(node) ||
    ts.isMethodDeclaration(node) ||
    ts.isGetAccessorDeclaration(node) ||
    ts.isSetAccessorDeclaration(node)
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
  if (
    ts.isBinaryExpression(parent) &&
    parent.operatorToken.kind === ts.SyntaxKind.EqualsToken &&
    ts.isIdentifier(parent.left)
  ) {
    return parent.left.text;
  }
  return "<anonymous>";
}

function unwrapExpr(expr: ts.Expression): ts.Expression {
  let current = expr;
  while (
    ts.isParenthesizedExpression(current) ||
    ts.isAsExpression(current) ||
    ts.isNonNullExpression(current)
  ) {
    current = current.expression;
  }
  return current;
}

function isErrorLikeReceiver(
  expr: ts.Expression,
  catchVars: ReadonlySet<string>,
): boolean {
  const unwrapped = unwrapExpr(expr);
  if (ts.isIdentifier(unwrapped)) {
    if (catchVars.has(unwrapped.text)) return true;
    return /^(?:err|error|e|cause|reason|failure|ex|exc|[a-z][A-Za-z0-9]*Error|[a-z][A-Za-z0-9]*Err)$/.test(
      unwrapped.text,
    );
  }
  return false;
}

function isErrorMessageExpr(
  expr: ts.Expression,
  tainted: ReadonlySet<string>,
  catchVars: ReadonlySet<string>,
): boolean {
  const unwrapped = unwrapExpr(expr);
  if (ts.isIdentifier(unwrapped)) {
    return tainted.has(unwrapped.text);
  }
  if (ts.isPropertyAccessExpression(unwrapped)) {
    return (
      unwrapped.name.text === "message" &&
      isErrorLikeReceiver(unwrapped.expression, catchVars)
    );
  }
  if (ts.isCallExpression(unwrapped)) {
    const callee = unwrapExpr(unwrapped.expression);
    if (
      ts.isPropertyAccessExpression(callee) &&
      NORMALIZING_STRING_METHODS.has(callee.name.text) &&
      unwrapped.arguments.length === 0
    ) {
      return isErrorMessageExpr(callee.expression, tainted, catchVars);
    }
    if (
      ts.isIdentifier(callee) &&
      callee.text === "String" &&
      unwrapped.arguments.length === 1
    ) {
      const firstArg = unwrapped.arguments[0];
      if (firstArg !== undefined && isErrorLikeReceiver(firstArg, catchVars)) {
        return true;
      }
    }
  }
  if (ts.isConditionalExpression(unwrapped)) {
    return (
      isErrorMessageExpr(unwrapped.whenTrue, tainted, catchVars) ||
      isErrorMessageExpr(unwrapped.whenFalse, tainted, catchVars)
    );
  }
  if (
    ts.isBinaryExpression(unwrapped) &&
    (unwrapped.operatorToken.kind === ts.SyntaxKind.QuestionQuestionToken ||
      unwrapped.operatorToken.kind === ts.SyntaxKind.BarBarToken)
  ) {
    return (
      isErrorMessageExpr(unwrapped.left, tainted, catchVars) ||
      isErrorMessageExpr(unwrapped.right, tainted, catchVars)
    );
  }
  return false;
}

function isEmptyStringLiteral(expr: ts.Expression): boolean {
  const unwrapped = unwrapExpr(expr);
  return ts.isStringLiteralLike(unwrapped) && unwrapped.text.trim() === "";
}

function isComparisonOp(kind: ts.SyntaxKind): boolean {
  return (
    kind === ts.SyntaxKind.EqualsEqualsEqualsToken ||
    kind === ts.SyntaxKind.ExclamationEqualsEqualsToken ||
    kind === ts.SyntaxKind.EqualsEqualsToken ||
    kind === ts.SyntaxKind.ExclamationEqualsToken
  );
}

function collectCatchVars(body: ts.Node): Set<string> {
  const vars = new Set<string>();
  function visit(node: ts.Node): void {
    if (node !== body && isFunctionLike(node)) return;
    if (
      ts.isCatchClause(node) &&
      node.variableDeclaration &&
      ts.isIdentifier(node.variableDeclaration.name)
    ) {
      vars.add(node.variableDeclaration.name.text);
    }
    ts.forEachChild(node, visit);
  }
  visit(body);
  return vars;
}

function collectTaintedVars(
  body: ts.Node,
  catchVars: ReadonlySet<string>,
): Set<string> {
  const tainted = new Set<string>();
  let changed = true;
  while (changed) {
    changed = false;
    function visit(node: ts.Node): void {
      if (node !== body && isFunctionLike(node)) return;
      if (
        ts.isVariableDeclaration(node) &&
        ts.isIdentifier(node.name) &&
        node.initializer &&
        isErrorMessageExpr(node.initializer, tainted, catchVars) &&
        !tainted.has(node.name.text)
      ) {
        tainted.add(node.name.text);
        changed = true;
      } else if (
        ts.isBinaryExpression(node) &&
        node.operatorToken.kind === ts.SyntaxKind.EqualsToken &&
        ts.isIdentifier(node.left) &&
        isErrorMessageExpr(node.right, tainted, catchVars) &&
        !tainted.has(node.left.text)
      ) {
        tainted.add(node.left.text);
        changed = true;
      }
      ts.forEachChild(node, visit);
    }
    visit(body);
  }
  return tainted;
}

function scanFunctionBody(
  file: TypeScriptSourceFile,
  fn: ts.FunctionLikeDeclaration,
  violations: string[],
  usedExemptions: Set<string>,
): void {
  const body = fn.body;
  if (!body) return;
  const name = functionName(fn);
  const key = `lycaon-den/src/${file.rel}:${name}`;
  const catchVars = collectCatchVars(body);
  const tainted = collectTaintedVars(body, catchVars);

  let reportedForFn = false;
  function report(node: ts.Node, detail: string): void {
    if (reportedForFn) return;
    if (EXEMPTIONS.has(key)) {
      usedExemptions.add(key);
      reportedForFn = true;
      return;
    }
    const { line } = file.ast.getLineAndCharacterOfPosition(node.getStart(file.ast));
    violations.push(`${key} (line ${line + 1}): branches on error text via ${detail}`);
    reportedForFn = true;
  }

  function visit(node: ts.Node): void {
    if (node !== body && isFunctionLike(node)) {
      scanFunctionBody(file, node, violations, usedExemptions);
      return;
    }
    if (ts.isBinaryExpression(node) && isComparisonOp(node.operatorToken.kind)) {
      if (
        !isEmptyStringLiteral(node.left) &&
        !isEmptyStringLiteral(node.right) &&
        (isErrorMessageExpr(node.left, tainted, catchVars) ||
          isErrorMessageExpr(node.right, tainted, catchVars))
      ) {
        report(node, node.operatorToken.getText(file.ast));
      }
    } else if (
      ts.isSwitchStatement(node) &&
      isErrorMessageExpr(node.expression, tainted, catchVars)
    ) {
      report(node.expression, "switch");
    } else if (ts.isCallExpression(node)) {
      const callee = unwrapExpr(node.expression);
      if (ts.isPropertyAccessExpression(callee)) {
        if (
          FORBIDDEN_STRING_METHODS.has(callee.name.text) &&
          isErrorMessageExpr(callee.expression, tainted, catchVars)
        ) {
          report(node, `.${callee.name.text}()`);
        } else if (
          callee.name.text === "test" &&
          node.arguments.length === 1
        ) {
          const firstArg = node.arguments[0];
          if (
            firstArg !== undefined &&
            isErrorMessageExpr(firstArg, tainted, catchVars)
          ) {
            report(node, "regex .test()");
          }
        }
      }
    }
    ts.forEachChild(node, visit);
  }
  visit(body);
}

describe(
  "error text discriminator contract",
  { timeout: VITEST_REPOSITORY_SCAN_TIMEOUT_MS },
  () => {
    it("forbids branching on error.message prose in Den production code", () => {
      const corpus = loadTypeScriptCorpus(denSourceRoot, { excludeTests: true });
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
            scanFunctionBody(file, node, violations, usedExemptions);
            return;
          }
          ts.forEachChild(node, walk);
        }
        walk(file.ast);
      }

      const staleExemptions = [...EXEMPTIONS.keys()].filter(
        (key) => !usedExemptions.has(key),
      );
      expect(staleExemptions, "stale error-text exemptions").toEqual([]);
      expect(violations, "error-text discriminator violations").toEqual([]);
    });
  },
);
