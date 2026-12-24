import { readFileSync } from "node:fs";
import path from "node:path";
import ts from "typescript";
import { getVocabRegistry, isScannedDenFile, namedGeneratedUnionInTypeNode } from "./vocab-type-discovery.js";

const root = path.resolve(import.meta.dirname, "../../src");
const { vocabularies } = JSON.parse(readFileSync(
  path.resolve(root, "../../schemas/wire_vocabularies.generated.json"), "utf8",
));

function matchingGroups(vocab, values) {
  const members = new Set(values);
  if (members.size < 2) return [];
  return Object.entries(vocabularies[vocab.name]?.groups ?? {})
    .filter(([, group]) => members.size === group.length && group.every(value => members.has(value)))
    .map(([name]) => name)
    .sort();
}

function receiver(checker, expression) {
  const symbols = [];
  while (ts.isPropertyAccessExpression(expression)) {
    const symbol = checker.getSymbolAtLocation(expression.name);
    if (!symbol) return;
    symbols.push(symbol);
    expression = expression.expression;
  }
  if (!ts.isIdentifier(expression)) return;
  const base = checker.getSymbolAtLocation(expression);
  if (base) return [...symbols, base];
}

function comparisons(node, operator, output) {
  if (node.type === "LogicalExpression" && node.operator === operator) {
    comparisons(node.left, operator, output);
    comparisons(node.right, operator, output);
  } else if (node.type === "BinaryExpression" &&
      (operator === "||" ? ["===", "=="] : ["!==", "!="]).includes(node.operator)) {
    output.push(node);
  }
}

function booleanColumns(checker, rows) {
  const columns = new Map();
  for (const row of rows.properties) {
    if (!ts.isPropertyAssignment(row)) continue;
    const computed = ts.isComputedPropertyName(row.name) && checker.getTypeAtLocation(row.name.expression);
    const key = computed && computed.isStringLiteral() ? computed.value : row.name.text;
    if (key === undefined) continue;
    const cells = ts.isObjectLiteralExpression(row.initializer) ? row.initializer.properties : [row];
    for (const cell of cells) {
      if (!ts.isPropertyAssignment(cell)) continue;
      const name = cell === row ? "" : cell.name.getText();
      const column = columns.get(name) ?? new Map();
      if (cell.initializer.kind === ts.SyntaxKind.TrueKeyword) column.set(key, true);
      if (cell.initializer.kind === ts.SyntaxKind.FalseKeyword) column.set(key, false);
      columns.set(name, column);
    }
  }
  return columns;
}

export default {
  meta: {
    type: "problem",
    schema: [],
    messages: { duplicate: "Membership matches {{vocab}} groups {{groups}}. Select the predicate for this decision." },
  },
  create(context) {
    if (!isScannedDenFile(root, context.filename)) return {};
    const { program, esTreeNodeToTSNodeMap: nodes } = context.sourceCode.parserServices;
    if (!program) return {};
    const checker = program.getTypeChecker();
    const registry = getVocabRegistry(program, root);
    const resolve = type => namedGeneratedUnionInTypeNode(checker, registry, root, type, new Set());
    function report(node, vocab, values) {
      const matches = matchingGroups(vocab, values);
      if (matches.length) {
        context.report({ node, messageId: "duplicate", data: { vocab: vocab.name, groups: matches.join(", ") } });
      }
    }

    function constant(expression) {
      const symbol = checker.getSymbolAtLocation(expression);
      const decl = symbol?.valueDeclaration;
      if (!decl || !ts.isPropertyAssignment(decl) || !ts.isStringLiteral(decl.initializer)) return;
      if (decl.getSourceFile().fileName !== path.join(root, "api/vocab.generated.ts")) return;
      const record = ts.findAncestor(decl, ts.isSatisfiesExpression)?.type;
      if (!record || !ts.isTypeReferenceNode(record)) return;
      const valueType = record.typeArguments?.[1];
      const vocab = valueType && resolve(valueType);
      if (vocab) return { vocab, value: decl.initializer.text };
    }

    return {
      LogicalExpression(node) {
        if (node.operator === "??" || node.parent.operator === node.operator) return;
        const terms = [];
        comparisons(node, node.operator, terms);
        if (terms.length < 2) return;
        const sets = [];
        for (const term of terms) {
          const left = nodes.get(term.left);
          const right = nodes.get(term.right);
          const rhs = constant(right);
          const member = rhs ?? constant(left);
          if (!member) continue;
          const subject = receiver(checker, rhs ? left : right);
          if (!subject) continue;
          let set = sets.find(entry => entry.vocab === member.vocab && entry.subject.length === subject.length &&
            entry.subject.every((symbol, i) => symbol === subject[i]));
          if (!set) {
            set = { vocab: member.vocab, subject, values: [] };
            sets.push(set);
          }
          set.values.push(member.value);
        }
        for (const set of sets) report(node, set.vocab, set.values);
      },
      ObjectExpression(node) {
        const rows = nodes.get(node);
        let outer = rows.parent;
        while (ts.isAsExpression(outer) || ts.isParenthesizedExpression(outer)) outer = outer.parent;
        if (!ts.isSatisfiesExpression(outer) && !ts.isVariableDeclaration(outer)) return;
        const type = outer.type;
        if (!type || !ts.isTypeReferenceNode(type) || type.typeArguments?.length !== 2) return;
        const vocab = resolve(type.typeArguments[0]);
        if (!vocab) return;
        for (const column of booleanColumns(checker, rows).values()) {
          if (column.size !== vocab.members.size || ![...vocab.members].every(value => column.has(value))) continue;
          report(node, vocab, [...vocab.members].filter(value => column.get(value)));
        }
      },
    };
  },
};

const declarations = `
import type { CodeScan, CodeScanStatus, WorkerStatus } from "./types.ts";
import { CODE_SCAN_STATUS as S, WORKER_STATUS as W } from "./vocab.generated.ts";
declare const worker: WorkerStatus;
declare const a: CodeScan;
declare const b: CodeScan;
`;
export const cases = [
  { code: "worker === W.PENDING || worker === W.RUNNING", errors: 1, marker: "contends, executing" },
  { code: "a.status === S.PENDING || S.RUNNING === a.status", errors: 1 },
  { code: "a.status !== S.PENDING && a.status !== S.RUNNING", errors: 1 },
  { code: "a.status === S.PENDING || b.status === S.RUNNING", errors: 0 },
  { code: "a.status === S.PENDING || a.status === S.FAILED", errors: 0 },
  { code: `const table = {
    [S.PENDING]: { live: true }, running: { live: true }, complete: { live: false },
    failed: { live: false }, timed_out: { live: false }, canceled: { live: false }, superseded: { live: false },
  } as const satisfies Record<CodeScan["status"], {live: boolean}>;`, errors: 1 },
].map(entry => ({ ...entry, file: "src/api/http.ts", code: declarations + entry.code }));
