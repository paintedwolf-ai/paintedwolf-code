import * as ts from "typescript";
import {
  isScannedProductionFile,
  matchVocabExpression,
  nonEmptyStringLiteral,
  resolvedMemberValue,
  toRelPath,
  type VocabProgramAnalysis,
  type VocabUnion,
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
    scanFileLiterals(sf, rel, analysis, violations);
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
    scanFileExhaustiveness(sf, rel, analysis, violations);
  }
  return sortViolations(violations);
}

function scanFileLiterals(
  sf: ts.SourceFile,
  rel: string,
  analysis: VocabProgramAnalysis,
  out: VocabViolation[],
): void {
  const visit = (node: ts.Node): void => {
    if (ts.isBinaryExpression(node) && isEqualityOperator(node.operatorToken.kind)) {
      checkBinaryLiteral(sf, rel, analysis, node, out);
    } else if (ts.isSwitchStatement(node)) {
      checkSwitchLiteral(sf, rel, analysis, node, out);
    }
    ts.forEachChild(node, visit);
  };
  visit(sf);
}

function checkBinaryLiteral(
  sf: ts.SourceFile,
  rel: string,
  analysis: VocabProgramAnalysis,
  expr: ts.BinaryExpression,
  out: VocabViolation[],
): void {
  const leftLit = nonEmptyStringLiteral(expr.left);
  const rightLit = nonEmptyStringLiteral(expr.right);
  if (leftLit !== undefined && rightLit === undefined) {
    const vocab = matchVocabExpression(analysis, expr.right);
    if (vocab) {
      out.push({
        rule: "vocab-values-use-declared-constants",
        file: rel,
        line: lineOf(sf, expr.left),
        message: `string literal "${leftLit}" compared with generated union ${vocab.name}`,
      });
    }
  } else if (rightLit !== undefined && leftLit === undefined) {
    const vocab = matchVocabExpression(analysis, expr.left);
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
  analysis: VocabProgramAnalysis,
  stmt: ts.SwitchStatement,
  out: VocabViolation[],
): void {
  const vocab = matchVocabExpression(analysis, stmt.expression);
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
  analysis: VocabProgramAnalysis,
  out: VocabViolation[],
): void {
  const visit = (node: ts.Node): void => {
    if (ts.isSwitchStatement(node)) {
      checkSwitchExhaustiveness(sf, rel, analysis, node, out);
    } else if (
      ts.isBinaryExpression(node) &&
      (node.operatorToken.kind === ts.SyntaxKind.QuestionQuestionToken ||
        node.operatorToken.kind === ts.SyntaxKind.BarBarToken)
    ) {
      checkFallbackDefault(sf, rel, analysis, node, out);
    }
    ts.forEachChild(node, visit);
  };
  visit(sf);
}

function checkSwitchExhaustiveness(
  sf: ts.SourceFile,
  rel: string,
  analysis: VocabProgramAnalysis,
  stmt: ts.SwitchStatement,
  out: VocabViolation[],
): void {
  const vocab = matchVocabExpression(analysis, stmt.expression);
  if (!vocab) return;

  const covered = new Set<string>();
  let defaultClause: ts.DefaultClause | undefined;
  for (const clause of stmt.caseBlock.clauses) {
    if (ts.isDefaultClause(clause)) {
      defaultClause = clause;
      continue;
    }
    const val = resolvedMemberValue(analysis.checker, clause.expression, vocab);
    if (val !== undefined) covered.add(val);
  }

  if (defaultClause) {
    const defaulted = defaultReturnsOrAssignsMember(analysis, defaultClause, vocab);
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
  if (defaultClause && statementsAlwaysReject(analysis, defaultClause.statements)) return;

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
    message: `switch on ${vocab.name} omits ${missing.length} member(s) (${preview}) and default does not reject on every reachable path`,
  });
}

function checkFallbackDefault(
  sf: ts.SourceFile,
  rel: string,
  analysis: VocabProgramAnalysis,
  expr: ts.BinaryExpression,
  out: VocabViolation[],
): void {
  const vocab = matchVocabExpression(analysis, expr.left);
  if (!vocab) return;
  const member = resolvedMemberValue(analysis.checker, expr.right, vocab);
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
  analysis: VocabProgramAnalysis,
  clause: ts.DefaultClause,
  vocab: VocabUnion,
): { member: string; node: ts.Node } | undefined {
  let found: { member: string; node: ts.Node } | undefined;
  const visit = (node: ts.Node): void => {
    if (found || ts.isFunctionLike(node)) return;
    if (ts.isReturnStatement(node) && node.expression) {
      const member = resolvedMemberValue(analysis.checker, node.expression, vocab);
      if (member !== undefined) {
        found = { member, node: node.expression };
        return;
      }
    }
    if (
      ts.isBinaryExpression(node) &&
      node.operatorToken.kind === ts.SyntaxKind.EqualsToken &&
      matchVocabExpression(analysis, node.left)?.name === vocab.name
    ) {
      const member = resolvedMemberValue(analysis.checker, node.right, vocab);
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

function statementsAlwaysReject(
  analysis: VocabProgramAnalysis,
  statements: readonly ts.Statement[],
): boolean {
  for (const stmt of statements) {
    if (statementAlwaysRejects(analysis, stmt)) return true;
    if (
      ts.isBreakStatement(stmt) ||
      ts.isContinueStatement(stmt) ||
      ts.isReturnStatement(stmt)
    ) {
      return false;
    }
  }
  return false;
}

function statementAlwaysRejects(
  analysis: VocabProgramAnalysis,
  stmt: ts.Statement,
): boolean {
  if (ts.isBlock(stmt)) {
    return statementsAlwaysReject(analysis, stmt.statements);
  }
  if (ts.isLabeledStatement(stmt)) {
    return statementAlwaysRejects(analysis, stmt.statement);
  }
  if (ts.isThrowStatement(stmt)) {
    return true;
  }
  if (ts.isExpressionStatement(stmt)) {
    return isNeverReturningCall(analysis, stmt.expression);
  }
  if (ts.isReturnStatement(stmt)) {
    if (!stmt.expression) return false;
    return (
      isNeverReturningCall(analysis, stmt.expression) ||
      isConstructedBuiltinError(analysis, stmt.expression)
    );
  }
  if (ts.isIfStatement(stmt)) {
    if (!stmt.elseStatement) return false;
    return (
      statementAlwaysRejects(analysis, stmt.thenStatement) &&
      statementAlwaysRejects(analysis, stmt.elseStatement)
    );
  }
  if (ts.isTryStatement(stmt)) {
    if (
      stmt.finallyBlock &&
      statementsAlwaysReject(analysis, stmt.finallyBlock.statements)
    ) {
      return true;
    }
    const tryRejects = statementsAlwaysReject(analysis, stmt.tryBlock.statements);
    if (!stmt.catchClause) return tryRejects;
    return (
      tryRejects &&
      statementsAlwaysReject(analysis, stmt.catchClause.block.statements)
    );
  }
  if (ts.isSwitchStatement(stmt)) {
    let hasDefault = false;
    for (const clause of stmt.caseBlock.clauses) {
      if (ts.isDefaultClause(clause)) hasDefault = true;
      if (!statementsAlwaysReject(analysis, clause.statements)) return false;
    }
    return hasDefault;
  }
  return false;
}

function isNeverReturningCall(
  analysis: VocabProgramAnalysis,
  expr: ts.Expression,
): boolean {
  let current = expr;
  while (ts.isParenthesizedExpression(current)) current = current.expression;
  if (!ts.isCallExpression(current)) return false;
  const sig = analysis.checker.getResolvedSignature(current);
  if (!sig) return false;
  const retType = sig.getReturnType();
  return (retType.flags & ts.TypeFlags.Never) !== 0;
}

function isConstructedBuiltinError(
  analysis: VocabProgramAnalysis,
  expr: ts.Expression,
): boolean {
  let current = expr;
  while (ts.isParenthesizedExpression(current)) current = current.expression;
  if (!ts.isNewExpression(current)) return false;
  const type = analysis.checker.getTypeAtLocation(current);
  return inheritsBuiltinError(analysis, type, new Set<ts.Type>());
}

function inheritsBuiltinError(
  analysis: VocabProgramAnalysis,
  type: ts.Type,
  visited: Set<ts.Type>,
): boolean {
  if (visited.has(type)) return false;
  visited.add(type);
  const sym = type.getSymbol();
  if (sym && sym.getName() === "Error") {
    for (const decl of sym.getDeclarations() ?? []) {
      if (analysis.program.isSourceFileDefaultLibrary(decl.getSourceFile())) {
        return true;
      }
    }
  }
  const baseTypes = type.getBaseTypes();
  if (!baseTypes) return false;
  for (const base of baseTypes) {
    if (inheritsBuiltinError(analysis, base, visited)) return true;
  }
  return false;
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
