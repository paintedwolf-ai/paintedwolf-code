import path from "node:path";
import {
  getVocabRegistry,
  isLocalNonMemberSentinel,
  isScannedDenFile,
  matchVocabTSExpr,
  nonEmptyTSStringLiteral,
} from "./vocab-type-discovery.js";

const EQUALITY_OPS = new Set(["===", "!==", "==", "!="]);
const DEN_SRC_ROOT = path.resolve(import.meta.dirname, "../../src");

export default {
  meta: {
    type: "problem",
    docs: {
      description:
        "Use declared vocabulary constants instead of string literals when comparing or switching on generated union types.",
    },
    schema: [],
    messages: {
      compare: 'String literal "{{literal}}" compared with generated union {{vocab}}; use a declared constant.',
      switchCase: 'String literal "{{literal}}" in switch case on generated union {{vocab}}; use a declared constant.',
    },
  },
  create(context) {
    const filename = context.filename;
    if (!isScannedDenFile(DEN_SRC_ROOT, filename)) return {};
    const services = context.sourceCode.parserServices;
    if (!services?.program || !services.esTreeNodeToTSNodeMap) return {};

    const registry = getVocabRegistry(services.program, DEN_SRC_ROOT);
    if (registry.unions.length === 0) return {};

    return {
      BinaryExpression(node) {
        if (!EQUALITY_OPS.has(node.operator)) return;
        const leftTS = services.esTreeNodeToTSNodeMap.get(node.left);
        const rightTS = services.esTreeNodeToTSNodeMap.get(node.right);
        if (!leftTS || !rightTS) return;

        const leftLit = nonEmptyTSStringLiteral(leftTS);
        const rightLit = nonEmptyTSStringLiteral(rightTS);
        if (leftLit !== undefined && rightLit === undefined) {
          const vocab = matchVocabTSExpr(services.program, registry, DEN_SRC_ROOT, rightTS);
          if (vocab && !isLocalNonMemberSentinel(services.program, rightTS, vocab, leftLit)) {
            context.report({ node: node.left, messageId: "compare", data: { literal: leftLit, vocab: vocab.name } });
          }
        } else if (rightLit !== undefined && leftLit === undefined) {
          const vocab = matchVocabTSExpr(services.program, registry, DEN_SRC_ROOT, leftTS);
          if (vocab && !isLocalNonMemberSentinel(services.program, leftTS, vocab, rightLit)) {
            context.report({ node: node.right, messageId: "compare", data: { literal: rightLit, vocab: vocab.name } });
          }
        }
      },
      SwitchStatement(node) {
        const discTS = services.esTreeNodeToTSNodeMap.get(node.discriminant);
        if (!discTS) return;
        const vocab = matchVocabTSExpr(services.program, registry, DEN_SRC_ROOT, discTS);
        if (!vocab) return;
        for (const clause of node.cases) {
          if (!clause.test) continue;
          const testTS = services.esTreeNodeToTSNodeMap.get(clause.test);
          if (!testTS) continue;
          const lit = nonEmptyTSStringLiteral(testTS);
          if (lit !== undefined && !isLocalNonMemberSentinel(services.program, discTS, vocab, lit)) {
            context.report({ node: clause.test, messageId: "switchCase", data: { literal: lit, vocab: vocab.name } });
          }
        }
      },
    };
  },
};

const DECLARATIONS = `
import type {
  ApprovalGrantCategory,
  ApprovalPathAccess,
  MessageKind,
  NavigationEntryKind,
  TaskScopeMode,
  WorkerStatus,
} from "./types.ts";
const DRAFT = "draft" as const satisfies MessageKind;
type LocalDirection = "asc" | "desc";
type UnrelatedLocalAccess = "read" | "write";
type ExtendedFilter = ApprovalGrantCategory | "all";
type ExtendedEntryKind = NavigationEntryKind | "unknown" | "missing";
type Alias1 = WorkerStatus;
type Alias2 = Alias1;
type Alias3 = Alias2;
type Alias4 = Alias3;
type Alias5 = Alias4;
type Alias6 = Alias5;
declare const kind: MessageKind | undefined;
declare const status: WorkerStatus;
declare const deepAlias: Alias6;
declare const localDir: LocalDirection;
declare const localAccess: UnrelatedLocalAccess;
declare const access: ApprovalPathAccess;
declare const mode: TaskScopeMode;
declare const filter: ExtendedFilter;
declare const entryKind: ExtendedEntryKind;
`;

export const cases = [
  { code: 'if (kind === "draft") {}', errors: 1 },
  { code: 'if ("agent_note" !== kind) {}', errors: 1 },
  { code: 'switch (kind) { case "draft": break; default: break; }', errors: 1 },
  { code: 'if (deepAlias === "pending") {}', errors: 1 },
  { code: 'const s1 = status; const s2 = s1; const s3 = s2; const s4 = s3; const s5 = s4; const s6 = s5; if (s6 === "running") {}', errors: 1 },
  { code: 'if (status === "pending") {} else if (status === "running") {} else if (status === "complete") {}', errors: 3 },
  { code: 'if (access === "read" && mode === "write") {}', errors: 2 },
  { code: 'if (filter === "all") {}', errors: 0 },
  { code: 'if (entryKind === "unknown" || entryKind === "missing") {}', errors: 0 },
  { code: 'switch (filter) { case "all": break; default: break; }', errors: 0 },
  { code: 'if (entryKind === "file") {}', errors: 1 },
  { code: 'switch (entryKind) { case "unknown": break; case "file": break; default: break; }', errors: 1 },
  { code: 'if (kind === DRAFT) {}', errors: 0 },
  { code: 'if (localDir === "asc") {}', errors: 0 },
  { code: 'if (localAccess === "read") {}', errors: 0 },
].map((entry) => ({ ...entry, file: "src/api/http.ts", code: DECLARATIONS + entry.code }));
