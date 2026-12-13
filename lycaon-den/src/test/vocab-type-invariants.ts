import * as ts from "typescript";
import {
  isScannedProductionFile,
  matchVocabType,
  nonEmptyStringLiteral,
  resolvedMemberValue,
  signatureOf,
  toRelPath,
  type VocabProgramAnalysis,
  type VocabUnion,
  type VocabUnionRegistry,
} from "./vocab-type-discovery.ts";

export type VocabViolation = {
  readonly rule:
    | "vocab-values-use-declared-constants"
    | "vocab-switches-and-defaults-are-exhaustive";
  readonly file: string;
  readonly line: number;
  readonly message: string;
};

export function findVocabLiteralViolations(
  analysis: VocabProgramAnalysis,
): readonly VocabViolation[] {
  const violations: VocabViolation[] = [];
  for (const sf of analysis.program.getSourceFiles()) {
    const rel = toRelPath(analysis.root, sf.fileName);
    if (!isScannedProductionFile(rel)) continue;
    scanFileLiterals(sf, rel, analysis.checker, analysis.registry, violations);
  }
  return sortViolations(violations);
}

export function findVocabExhaustivenessViolations(
  analysis: VocabProgramAnalysis,
): readonly VocabViolation[] {
  const violations: VocabViolation[] = [];
  for (const sf of analysis.program.getSourceFiles()) {
    const rel = toRelPath(analysis.root, sf.fileName);
    if (!isScannedProductionFile(rel)) continue;
    scanFileExhaustiveness(sf, rel, analysis.checker, analysis.registry, violations);
  }
  return sortViolations(violations);
}

function scanFileLiterals(
  sf: ts.SourceFile,
  rel: string,
  checker: ts.TypeChecker,
  registry: VocabUnionRegistry,
  out: VocabViolation[],
): void {
  const visit = (node: ts.Node): void => {
    if (ts.isBinaryExpression(node) && isEqualityOperator(node.operatorToken.kind)) {
      checkBinaryLiteral(sf, rel, checker, registry, node, out);
    } else if (ts.isSwitchStatement(node)) {
      checkSwitchLiteral(sf, rel, checker, registry, node, out);
    }
    ts.forEachChild(node, visit);
  };
  visit(sf);
}

function checkBinaryLiteral(
  sf: ts.SourceFile,
  rel: string,
  checker: ts.TypeChecker,
  registry: VocabUnionRegistry,
  expr: ts.BinaryExpression,
  out: VocabViolation[],
): void {
  const leftLit = nonEmptyStringLiteral(expr.left);
  const rightLit = nonEmptyStringLiteral(expr.right);
  if (leftLit !== undefined && rightLit === undefined) {
    const vocab = matchVocabType(registry, checker.getTypeAtLocation(expr.right));
    if (vocab) {
      out.push({
        rule: "vocab-values-use-declared-constants",
        file: rel,
        line: lineOf(sf, expr.left),
        message: `string literal "${leftLit}" compared with generated union ${vocab.name}`,
      });
    }
  } else if (rightLit !== undefined && leftLit === undefined) {
    const vocab = matchVocabType(registry, checker.getTypeAtLocation(expr.left));
    if (vocab) {
      out.push({
        rule: "vocab-values-use-declared-constants",
        file: rel,
        line: lineOf(sf, expr.right),
        message: `string literal "${rightLit}" compared with generated union ${vocab.name}`,
      });
    }
  }
}

function checkSwitchLiteral(
  sf: ts.SourceFile,
  rel: string,
  checker: ts.TypeChecker,
  registry: VocabUnionRegistry,
  stmt: ts.SwitchStatement,
  out: VocabViolation[],
): void {
  const vocab = matchVocabType(registry, checker.getTypeAtLocation(stmt.expression));
  if (!vocab) return;
  for (const clause of stmt.caseBlock.clauses) {
    if (!ts.isCaseClause(clause)) continue;
    const lit = nonEmptyStringLiteral(clause.expression);
    if (lit !== undefined) {
      out.push({
        rule: "vocab-values-use-declared-constants",
        file: rel,
        line: lineOf(sf, clause.expression),
        message: `string literal "${lit}" in switch case on generated union ${vocab.name}`,
      });
    }
  }
}

function scanFileExhaustiveness(
  sf: ts.SourceFile,
  rel: string,
  checker: ts.TypeChecker,
  registry: VocabUnionRegistry,
  out: VocabViolation[],
): void {
  const visit = (node: ts.Node): void => {
    if (ts.isSwitchStatement(node)) {
      checkSwitchExhaustiveness(sf, rel, checker, registry, node, out);
    } else if (
      ts.isBinaryExpression(node) &&
      (node.operatorToken.kind === ts.SyntaxKind.QuestionQuestionToken ||
        node.operatorToken.kind === ts.SyntaxKind.BarBarToken)
    ) {
      checkFallbackDefault(sf, rel, checker, registry, node, out);
    }
    ts.forEachChild(node, visit);
  };
  visit(sf);
}

function checkSwitchExhaustiveness(
  sf: ts.SourceFile,
  rel: string,
  checker: ts.TypeChecker,
  registry: VocabUnionRegistry,
  stmt: ts.SwitchStatement,
  out: VocabViolation[],
): void {
  const vocab = matchVocabType(registry, checker.getTypeAtLocation(stmt.expression));
  if (!vocab) return;

  const covered = new Set<string>();
  let defaultClause: ts.DefaultClause | undefined;
  for (const clause of stmt.caseBlock.clauses) {
    if (ts.isDefaultClause(clause)) {
      defaultClause = clause;
      continue;
    }
    const val = resolvedMemberValue(checker, clause.expression, vocab);
    if (val !== undefined) covered.add(val);
  }

  if (defaultClause) {
    const defaulted = defaultReturnsOrAssignsMember(checker, defaultClause, vocab);
    if (defaulted) {
      out.push({
        rule: "vocab-switches-and-defaults-are-exhaustive",
        file: rel,
        line: lineOf(sf, defaulted.node),
        message: `switch default on ${vocab.name} silently defaults to vocab member "${defaulted.member}"`,
      });
      return;
    }
  }

  const missing = vocab.sortedMembers.filter((m) => !covered.has(m));
  if (missing.length === 0) return;
  if (defaultClause && defaultClauseFailsClosed(defaultClause)) return;

  const preview = formatMissingPreview(missing);
  if (!defaultClause) {
    out.push({
      rule: "vocab-switches-and-defaults-are-exhaustive",
      file: rel,
      line: lineOf(sf, stmt),
      message: `switch on ${vocab.name} omits ${missing.length} member(s) (${preview}) without a fail-closed default`,
    });
    return;
  }
  out.push({
    rule: "vocab-switches-and-defaults-are-exhaustive",
    file: rel,
    line: lineOf(sf, defaultClause),
    message: `switch on ${vocab.name} omits ${missing.length} member(s) (${preview}) and default does not throw, return an error, or call assertNever`,
  });
}

function checkFallbackDefault(
  sf: ts.SourceFile,
  rel: string,
  checker: ts.TypeChecker,
  registry: VocabUnionRegistry,
  expr: ts.BinaryExpression,
  out: VocabViolation[],
): void {
  const vocab = matchVocabType(registry, checker.getTypeAtLocation(expr.left));
  if (!vocab) return;
  const member = resolvedMemberValue(checker, expr.right, vocab);
  if (member === undefined) return;
  const op = expr.operatorToken.kind === ts.SyntaxKind.QuestionQuestionToken ? "??" : "||";
  out.push({
    rule: "vocab-switches-and-defaults-are-exhaustive",
    file: rel,
    line: lineOf(sf, expr),
    message: `fallback "${op}" on ${vocab.name} silently defaults to vocab member "${member}"`,
  });
}

function defaultReturnsOrAssignsMember(
  checker: ts.TypeChecker,
  clause: ts.DefaultClause,
  vocab: VocabUnion,
): { member: string; node: ts.Node } | undefined {
  let found: { member: string; node: ts.Node } | undefined;
  const singleRegistry: VocabUnionRegistry = {
    unions: [vocab],
    byName: new Map([[vocab.name, vocab]]),
    bySignature: new Map([[signatureOf(vocab.sortedMembers), vocab]]),
  };
  const visit = (node: ts.Node): void => {
    if (found || ts.isFunctionLike(node)) return;
    if (ts.isReturnStatement(node) && node.expression) {
      const member = resolvedMemberValue(checker, node.expression, vocab);
      if (member !== undefined) {
        found = { member, node: node.expression };
        return;
      }
    }
    if (
      ts.isBinaryExpression(node) &&
      node.operatorToken.kind === ts.SyntaxKind.EqualsToken &&
      matchVocabType(singleRegistry, checker.getTypeAtLocation(node.left))
    ) {
      const member = resolvedMemberValue(checker, node.right, vocab);
      if (member !== undefined) {
        found = { member, node: node.right };
        return;
      }
    }
    ts.forEachChild(node, visit);
  };
  for (const stmt of clause.statements) visit(stmt);
  return found;
}

function defaultClauseFailsClosed(clause: ts.DefaultClause): boolean {
  let closed = false;
  const visit = (node: ts.Node): void => {
    if (closed || ts.isFunctionLike(node)) return;
    if (ts.isThrowStatement(node)) {
      closed = true;
      return;
    }
    if (ts.isCallExpression(node)) {
      const callee = node.expression;
      const name = ts.isIdentifier(callee)
        ? callee.text
        : ts.isPropertyAccessExpression(callee)
          ? callee.name.text
          : "";
      if (name.toLowerCase() === "assertnever") {
        closed = true;
        return;
      }
    }
    if (
      ts.isReturnStatement(node) &&
      node.expression &&
      ts.isNewExpression(node.expression) &&
      ts.isIdentifier(node.expression.expression) &&
      node.expression.expression.text.endsWith("Error")
    ) {
      closed = true;
      return;
    }
    ts.forEachChild(node, visit);
  };
  for (const stmt of clause.statements) visit(stmt);
  return closed;
}

function isEqualityOperator(kind: ts.SyntaxKind): boolean {
  return (
    kind === ts.SyntaxKind.EqualsEqualsEqualsToken ||
    kind === ts.SyntaxKind.ExclamationEqualsEqualsToken ||
    kind === ts.SyntaxKind.EqualsEqualsToken ||
    kind === ts.SyntaxKind.ExclamationEqualsToken
  );
}

function lineOf(sf: ts.SourceFile, node: ts.Node): number {
  return sf.getLineAndCharacterOfPosition(node.getStart(sf)).line + 1;
}

function formatMissingPreview(missing: readonly string[]): string {
  if (missing.length <= 3) return missing.join(", ");
  return `${missing.slice(0, 3).join(", ")}, +${missing.length - 3} more`;
}

function sortViolations(violations: VocabViolation[]): VocabViolation[] {
  return [...violations].sort((a, b) => {
    if (a.file !== b.file) return a.file < b.file ? -1 : 1;
    if (a.line !== b.line) return a.line - b.line;
    return a.message < b.message ? -1 : a.message > b.message ? 1 : 0;
  });
}
