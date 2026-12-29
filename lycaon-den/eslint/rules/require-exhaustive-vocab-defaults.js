import path from "node:path";
import ts from "typescript";
import {
  getVocabRegistry,
  isScannedDenFile,
  matchVocabTSExpr,
  resolvedMemberValue,
} from "./vocab-type-discovery.js";

const DEN_SRC_ROOT = path.resolve(import.meta.dirname, "../../src");

export default {
  meta: {
    type: "problem",
    docs: {
      description:
        "Switches over generated vocabulary unions must be exhaustive or reject on every reachable default path; disallow silent vocab-member fallbacks.",
    },
    schema: [],
    messages: {
      defaultMember: 'Switch default on {{vocab}} silently defaults to vocab member "{{member}}".',
      missingNoDefault: "Switch on {{vocab}} omits {{count}} member(s) ({{preview}}) without a fail-closed default.",
      missingOpenDefault:
        "Switch on {{vocab}} omits {{count}} member(s) ({{preview}}) and default does not reject on every reachable path.",
      fallbackMember: 'Fallback "{{op}}" on {{vocab}} silently defaults to vocab member "{{member}}".',
    },
  },
  create(context) {
    const filename = context.filename;
    if (!isScannedDenFile(DEN_SRC_ROOT, filename)) return {};
    const services = context.sourceCode.parserServices;
    if (!services?.program || !services.esTreeNodeToTSNodeMap) return {};

    const program = services.program;
    const checker = program.getTypeChecker();
    const registry = getVocabRegistry(program, DEN_SRC_ROOT);
    if (registry.unions.length === 0) return {};

    return {
      SwitchStatement(node) {
        const discTS = services.esTreeNodeToTSNodeMap.get(node.discriminant);
        if (!discTS) return;
        const vocab = matchVocabTSExpr(program, registry, DEN_SRC_ROOT, discTS);
        if (!vocab) return;

        const covered = new Set();
        let defaultClauseEstree;
        let defaultClauseTS;
        for (const clause of node.cases) {
          if (!clause.test) {
            defaultClauseEstree = clause;
            defaultClauseTS = services.esTreeNodeToTSNodeMap.get(clause);
            continue;
          }
          const testTS = services.esTreeNodeToTSNodeMap.get(clause.test);
          if (!testTS) continue;
          const val = resolvedMemberValue(checker, testTS, vocab);
          if (val !== undefined) covered.add(val);
        }

        if (defaultClauseTS && ts.isDefaultClause(defaultClauseTS)) {
          const defaulted = defaultReturnsOrAssignsMember(program, registry, DEN_SRC_ROOT, defaultClauseTS, vocab);
          if (defaulted) {
            context.report({
              node: defaultClauseEstree,
              messageId: "defaultMember",
              data: { vocab: vocab.name, member: defaulted },
            });
            return;
          }
        }

        const missing = vocab.sortedMembers.filter((m) => !covered.has(m));
        if (missing.length === 0) return;
        if (defaultClauseTS && ts.isDefaultClause(defaultClauseTS) && statementsAlwaysReject(program, checker, defaultClauseTS.statements)) {
          return;
        }

        const preview = formatMissingPreview(missing);
        if (!defaultClauseEstree) {
          context.report({
            node,
            messageId: "missingNoDefault",
            data: { vocab: vocab.name, count: String(missing.length), preview },
          });
          return;
        }
        context.report({
          node: defaultClauseEstree,
          messageId: "missingOpenDefault",
          data: { vocab: vocab.name, count: String(missing.length), preview },
        });
      },
      LogicalExpression(node) {
        if (node.operator !== "??" && node.operator !== "||") return;
        const leftTS = services.esTreeNodeToTSNodeMap.get(node.left);
        const rightTS = services.esTreeNodeToTSNodeMap.get(node.right);
        if (!leftTS || !rightTS) return;
        const vocab = matchVocabTSExpr(program, registry, DEN_SRC_ROOT, leftTS);
        if (!vocab) return;
        const member = resolvedMemberValue(checker, rightTS, vocab);
        if (member === undefined) return;
        context.report({
          node,
          messageId: "fallbackMember",
          data: { op: node.operator, vocab: vocab.name, member },
        });
      },
    };
  },
};

function defaultReturnsOrAssignsMember(program, registry, denSrcRoot, clause, vocab) {
  const checker = program.getTypeChecker();
  let found;
  const visit = (node) => {
    if (found || ts.isFunctionLike(node)) return;
    if (ts.isReturnStatement(node) && node.expression) {
      const member = resolvedMemberValue(checker, node.expression, vocab);
      if (member !== undefined) {
        found = member;
        return;
      }
    }
    if (
      ts.isBinaryExpression(node) &&
      node.operatorToken.kind === ts.SyntaxKind.EqualsToken &&
      matchVocabTSExpr(program, registry, denSrcRoot, node.left)?.name === vocab.name
    ) {
      const member = resolvedMemberValue(checker, node.right, vocab);
      if (member !== undefined) {
        found = member;
        return;
      }
    }
    ts.forEachChild(node, visit);
  };
  for (const stmt of clause.statements) visit(stmt);
  return found;
}

function statementsAlwaysReject(program, checker, statements) {
  const outcome = analyzeStatements(program, checker, statements);
  return !outcome.canContinue && !outcome.hasOrdinaryExit;
}

/**
 * Tracks whether control can continue past `statements` (`canContinue`) and
 * whether any reachable path exits normally via return/break/continue (`hasOrdinaryExit`).
 */
function analyzeStatements(program, checker, statements) {
  let canContinue = true;
  let hasOrdinaryExit = false;
  for (const stmt of statements) {
    if (!canContinue) break;
    const outcome = analyzeStatement(program, checker, stmt);
    if (outcome.hasOrdinaryExit) hasOrdinaryExit = true;
    canContinue = outcome.canContinue;
  }
  return { canContinue, hasOrdinaryExit };
}

function analyzeStatement(program, checker, stmt, loopLabels = new Set()) {
  if (ts.isBlock(stmt)) return analyzeStatements(program, checker, stmt.statements);
  if (ts.isLabeledStatement(stmt)) {
    const nextLabels = new Set(loopLabels);
    nextLabels.add(stmt.label.text);
    return analyzeStatement(program, checker, stmt.statement, nextLabels);
  }
  if (ts.isThrowStatement(stmt)) return { canContinue: false, hasOrdinaryExit: false };
  if (ts.isExpressionStatement(stmt)) {
    return isNeverReturningCall(checker, stmt.expression)
      ? { canContinue: false, hasOrdinaryExit: false }
      : { canContinue: true, hasOrdinaryExit: false };
  }
  if (ts.isReturnStatement(stmt)) {
    const rejects =
      stmt.expression !== undefined &&
      (isNeverReturningCall(checker, stmt.expression) || isConstructedBuiltinError(program, checker, stmt.expression));
    return { canContinue: false, hasOrdinaryExit: !rejects };
  }
  if (ts.isBreakStatement(stmt) || ts.isContinueStatement(stmt)) {
    return { canContinue: false, hasOrdinaryExit: true };
  }
  if (ts.isIfStatement(stmt)) {
    const thenOutcome = analyzeStatement(program, checker, stmt.thenStatement);
    const elseOutcome = stmt.elseStatement
      ? analyzeStatement(program, checker, stmt.elseStatement)
      : { canContinue: true, hasOrdinaryExit: false };
    return {
      canContinue: thenOutcome.canContinue || elseOutcome.canContinue,
      hasOrdinaryExit: thenOutcome.hasOrdinaryExit || elseOutcome.hasOrdinaryExit,
    };
  }
  if (ts.isTryStatement(stmt)) {
    const tryOutcome = analyzeStatements(program, checker, stmt.tryBlock.statements);
    const catchOutcome = stmt.catchClause
      ? analyzeStatements(program, checker, stmt.catchClause.block.statements)
      : undefined;
    const bodyCanContinue = catchOutcome ? (tryOutcome.canContinue || catchOutcome.canContinue) : tryOutcome.canContinue;
    const bodyOrdinaryExit = catchOutcome ? (tryOutcome.hasOrdinaryExit || catchOutcome.hasOrdinaryExit) : tryOutcome.hasOrdinaryExit;
    if (stmt.finallyBlock) {
      const finallyOutcome = analyzeStatements(program, checker, stmt.finallyBlock.statements);
      if (finallyOutcome.hasOrdinaryExit) {
        return { canContinue: false, hasOrdinaryExit: true };
      }
      if (!finallyOutcome.canContinue) {
        return { canContinue: false, hasOrdinaryExit: false };
      }
    }
    return { canContinue: bodyCanContinue, hasOrdinaryExit: bodyOrdinaryExit };
  }
  if (ts.isSwitchStatement(stmt)) {
    let hasDefault = false;
    let canContinue = false;
    let hasOrdinaryExit = false;
    for (const clause of stmt.caseBlock.clauses) {
      if (ts.isDefaultClause(clause)) hasDefault = true;
      const outcome = analyzeStatements(program, checker, clause.statements);
      if (outcome.canContinue) canContinue = true;
      if (outcome.hasOrdinaryExit) hasOrdinaryExit = true;
    }
    if (!hasDefault) canContinue = true;
    return { canContinue, hasOrdinaryExit };
  }
  if (
    ts.isForStatement(stmt) ||
    ts.isForInStatement(stmt) ||
    ts.isForOfStatement(stmt) ||
    ts.isWhileStatement(stmt) ||
    ts.isDoStatement(stmt)
  ) {
    // An ordinary return or a labeled break/continue targeting outside the loop
    // exits the enclosing default clause; unlabeled and locally labeled jumps stay local.
    const hasOrdinaryExit = loopHasOrdinaryExit(program, checker, stmt.statement, loopLabels);
    return { canContinue: true, hasOrdinaryExit };
  }
  return { canContinue: true, hasOrdinaryExit: false };
}

function loopHasOrdinaryExit(program, checker, root, outerLoopLabels) {
  let found = false;
  const visit = (node, localLabels) => {
    if (found || ts.isFunctionLike(node)) return;
    if (ts.isLabeledStatement(node)) {
      const nextLabels = new Set(localLabels);
      nextLabels.add(node.label.text);
      visit(node.statement, nextLabels);
      return;
    }
    if (ts.isReturnStatement(node)) {
      const rejects =
        node.expression !== undefined &&
        (isNeverReturningCall(checker, node.expression) || isConstructedBuiltinError(program, checker, node.expression));
      if (!rejects) {
        found = true;
        return;
      }
    }
    if ((ts.isBreakStatement(node) || ts.isContinueStatement(node)) && node.label) {
      if (!localLabels.has(node.label.text)) {
        found = true;
        return;
      }
    }
    ts.forEachChild(node, (child) => visit(child, localLabels));
  };
  visit(root, outerLoopLabels);
  return found;
}

function isNeverReturningCall(checker, expr) {
  let current = expr;
  while (ts.isParenthesizedExpression(current)) current = current.expression;
  if (!ts.isCallExpression(current)) return false;
  const sig = checker.getResolvedSignature(current);
  if (!sig) return false;
  return (sig.getReturnType().flags & ts.TypeFlags.Never) !== 0;
}

function isConstructedBuiltinError(program, checker, expr) {
  let current = expr;
  while (ts.isParenthesizedExpression(current)) current = current.expression;
  if (!ts.isNewExpression(current)) return false;
  return inheritsBuiltinError(program, checker.getTypeAtLocation(current), new Set());
}

function inheritsBuiltinError(program, type, visited) {
  if (visited.has(type)) return false;
  visited.add(type);
  const sym = type.getSymbol();
  if (sym && sym.getName() === "Error") {
    for (const decl of sym.getDeclarations() ?? []) {
      if (program.isSourceFileDefaultLibrary(decl.getSourceFile())) return true;
    }
  }
  for (const base of type.getBaseTypes() ?? []) {
    if (inheritsBuiltinError(program, base, visited)) return true;
  }
  return false;
}

function formatMissingPreview(missing) {
  if (missing.length <= 3) return missing.join(", ");
  return `${missing.slice(0, 3).join(", ")}, +${missing.length - 3} more`;
}

const DECLARATIONS = `
import type {
  ProviderCapabilityEvidence,
  SessionStatus,
  ThinkingCapabilityState,
} from "./types.ts";
const PREPARING = "preparing" as const satisfies SessionStatus;
const IDLE = "idle" as const satisfies SessionStatus;
const BUSY = "busy" as const satisfies SessionStatus;
const ERROR = "error" as const satisfies SessionStatus;
const THINK_SUPPORTED = "supported" as const satisfies ThinkingCapabilityState;
class FakeError { readonly label = "not an Error"; }
class DomainError extends Error {}
function assertNever(_x: unknown): void {}
function failUnreachable(x: never): never { throw new DomainError(String(x)); }
declare const status: SessionStatus;
declare const maybeStatus: SessionStatus | undefined;
declare const thinkingState: ThinkingCapabilityState;
declare const capabilityEvidence: ProviderCapabilityEvidence;
declare const debug: boolean;
`;

export const cases = [
  { code: "switch (status) { case IDLE: break; }", errors: 1 },
  { code: "switch (status) { case IDLE: break; default: if (debug) throw new Error('d'); break; }", errors: 1 },
  { code: "switch (status) { case IDLE: break; default: try { throw new Error('c'); } catch {} break; }", errors: 1 },
  { code: "switch (status) { case IDLE: break; default: assertNever(status); break; }", errors: 1 },
  { code: "function f() { switch (status) { case IDLE: return 'ok'; default: return new FakeError(); } }", errors: 1 },
  { code: "function f(): SessionStatus { switch (status) { case IDLE: return IDLE; default: return BUSY; } }", errors: 1 },
  { code: "export const x = maybeStatus ?? IDLE;", errors: 1 },
  { code: "export const y = maybeStatus || BUSY;", errors: 1 },
  { code: "switch (thinkingState) { case THINK_SUPPORTED: break; }", errors: 1, marker: "ThinkingCapabilityState" },
  { code: "switch (capabilityEvidence.state) { case 'supported': break; }", errors: 0 },
  { code: "switch (status) { case PREPARING: case IDLE: case BUSY: case ERROR: break; }", errors: 0 },
  { code: "function f() { switch (status) { case IDLE: return 'ok'; default: if (debug) return failUnreachable(status as never); else return new DomainError('bad'); } }", errors: 0 },
  { code: "switch (status) { case IDLE: break; default: try { throw new Error('a'); } catch { throw new DomainError('b'); } }", errors: 0 },
  { code: "function f() { switch (status) { case IDLE: return 1; default: if (debug) return 0; throw new Error('bad'); } }", errors: 1 },
  { code: "switch (status) { case IDLE: break; default: if (debug) break; throw new Error('bad'); }", errors: 1 },
  { code: "function f() { switch (status) { case IDLE: return 1; default: try { throw new Error('bad'); } finally { return 0; } } }", errors: 1 },
  { code: "function f() { switch (status) { case IDLE: return 1; default: for (const x of [0]) { if (debug) return x; } throw new Error('bad'); } }", errors: 1 },
  { code: "function f() { switch (status) { case IDLE: return 1; default: while (debug) { if (debug) return 0; } throw new Error('bad'); } }", errors: 1 },
  { code: "function f() { switch (status) { case IDLE: return 1; default: for (const x of [0]) { if (x > 0) break; } throw new Error('bad'); } }", errors: 0 },
  { code: "function f() { outer: switch (status) { case IDLE: return 1; default: for (const x of [0]) { if (x > 0) break outer; } throw new Error('bad'); } }", errors: 1 },
  { code: "function f() { outer: for (const y of [0]) { switch (status) { case IDLE: return 1; default: for (const x of [0]) { if (x > 0) continue outer; } throw new Error('bad'); } } }", errors: 1 },
  { code: "function f() { switch (status) { case IDLE: return 1; default: inner: for (const x of [0]) { if (x > 0) break inner; } throw new Error('bad'); } }", errors: 0 },
].map((entry) => ({ ...entry, file: "src/api/http.ts", code: DECLARATIONS + entry.code }));
