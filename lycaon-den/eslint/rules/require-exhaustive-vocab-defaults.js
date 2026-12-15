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
  for (const stmt of statements) {
    if (statementAlwaysRejects(program, checker, stmt)) return true;
    if (ts.isBreakStatement(stmt) || ts.isContinueStatement(stmt) || ts.isReturnStatement(stmt)) {
      return false;
    }
  }
  return false;
}

function statementAlwaysRejects(program, checker, stmt) {
  if (ts.isBlock(stmt)) return statementsAlwaysReject(program, checker, stmt.statements);
  if (ts.isLabeledStatement(stmt)) return statementAlwaysRejects(program, checker, stmt.statement);
  if (ts.isThrowStatement(stmt)) return true;
  if (ts.isExpressionStatement(stmt)) return isNeverReturningCall(checker, stmt.expression);
  if (ts.isReturnStatement(stmt)) {
    if (!stmt.expression) return false;
    return isNeverReturningCall(checker, stmt.expression) || isConstructedBuiltinError(program, checker, stmt.expression);
  }
  if (ts.isIfStatement(stmt)) {
    if (!stmt.elseStatement) return false;
    return statementAlwaysRejects(program, checker, stmt.thenStatement) && statementAlwaysRejects(program, checker, stmt.elseStatement);
  }
  if (ts.isTryStatement(stmt)) {
    if (stmt.finallyBlock && statementsAlwaysReject(program, checker, stmt.finallyBlock.statements)) return true;
    const tryRejects = statementsAlwaysReject(program, checker, stmt.tryBlock.statements);
    if (!stmt.catchClause) return tryRejects;
    return tryRejects && statementsAlwaysReject(program, checker, stmt.catchClause.block.statements);
  }
  if (ts.isSwitchStatement(stmt)) {
    let hasDefault = false;
    for (const clause of stmt.caseBlock.clauses) {
      if (ts.isDefaultClause(clause)) hasDefault = true;
      if (!statementsAlwaysReject(program, checker, clause.statements)) return false;
    }
    return hasDefault;
  }
  return false;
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
].map((entry) => ({ ...entry, file: "src/api/http.ts", code: DECLARATIONS + entry.code }));
