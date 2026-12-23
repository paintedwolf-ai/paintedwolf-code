import { join } from "node:path";
import * as ts from "typescript";
import { expect, it } from "vitest";
import { denRoot, denSourceRoot, loadSourceCorpus, requireNonEmpty } from "./source-corpus.ts";
import { VITEST_REPOSITORY_SCAN_TIMEOUT_MS } from "./vitest-timeouts.ts";

const controls = `
import type { Message } from "./api/types.ts";
declare const rows: Message[];
type Result = "hidden" | "visible";
const renamed = rows.filter(entry => entry.kind && entry.tool_result ? true : false);
function classify(row: Message): Result {
  const copy = row;
  const payload = copy.tool_result;
  return copy.kind && payload != null ? "hidden" : "visible";
}
const split = ({kind, tool_calls: calls}: Message) => !!kind && !!calls?.length;
function display(entry: Message): boolean {
  if (!entry.kind) return false;
  return entry.tool_result?.content === "ok";
}
const unrelated = (entry: { kind?: string; tool_result?: object }) => !!entry.kind && !!entry.tool_result;
const separate = (one: Message, two: Message) => !!one.kind && !!two.tool_result;
const indexed = (entry: Message) => !!entry["kind"] && "tool_result" in entry;
export {renamed, classify, split, display, unrelated, separate, indexed};
`;

function classifierProgram() {
  const corpus = loadSourceCorpus(denSourceRoot, { extensions: [".ts", ".tsx"], excludeTests: true });
  const files = requireNonEmpty("Den sources", corpus.select(file => !file.rel.startsWith("test/")));
  const config = ts.readConfigFile(join(denRoot, "tsconfig.json"), ts.sys.readFile);
  if (config.error) throw new Error(String(config.error.messageText));
  const { options, errors } = ts.convertCompilerOptionsFromJson(config.config.compilerOptions, denRoot);
  expect(errors).toEqual([]);
  const seed = join(denSourceRoot, "classifier-controls.ts");
  const sources = new Map(files.map(file => [file.path, file.text]));
  sources.set(seed, controls);
  const host = ts.createCompilerHost(options, true);
  const read = host.getSourceFile;
  host.getSourceFile = (path, language, ...rest) => {
    const text = sources.get(path);
    return text === undefined ? read(path, language, ...rest) : ts.createSourceFile(path, text, language, true);
  };
  const program = ts.createProgram([...sources.keys()], options, host);
  const file = (path: string) => {
    const source = program.getSourceFile(path);
    if (!source) throw new Error("Missing source " + path);
    return source;
  };
  return { program, files, file, seed };
}

function messageFields(checker: ts.TypeChecker, source: ts.SourceFile) {
  const alias = source.statements.find(
    (statement): statement is ts.TypeAliasDeclaration =>
      ts.isTypeAliasDeclaration(statement) && statement.name.text === "Message",
  );
  if (!alias) throw new Error("Missing Message schema");
  const message = checker.getTypeAtLocation(alias);
  const kind = message.getProperty("kind");
  if (!kind) throw new Error("Missing Message.kind");
  const payloads = requireNonEmpty("optional Message payloads", message.getProperties().filter(field => {
    if (!(field.flags & ts.SymbolFlags.Optional)) return false;
    const type = checker.getNonNullableType(checker.getTypeOfSymbolAtLocation(field, alias));
    return (type.flags & ts.TypeFlags.Object) !== 0;
  }));
  const fields = new Set([kind, ...payloads]);
  return (field: ts.Symbol | undefined) =>
    field && checker.getRootSymbols(field).find(symbol => fields.has(symbol));
}

function classifier(checker: ts.TypeChecker, fn: ts.FunctionLikeDeclaration): boolean {
  const signature = checker.getSignatureFromDeclaration(fn);
  if (!signature) return false;
  const result = checker.getNonNullableType(signature.getReturnType());
  const parts = result.isUnion() ? result.types : [result];
  return parts.every(type => (type.flags & (ts.TypeFlags.BooleanLike | ts.TypeFlags.StringLiteral)) !== 0);
}

function initializer(symbol?: ts.Symbol) {
  const decl = symbol?.valueDeclaration;
  return decl && ts.isVariableDeclaration(decl) ? decl.initializer : undefined;
}

function receiver(checker: ts.TypeChecker, expr: ts.Expression): ts.Symbol | undefined {
  const seen = new Set<ts.Symbol>();
  let symbol = checker.getSymbolAtLocation(expr);
  while (symbol && !seen.has(symbol)) {
    seen.add(symbol);
    const init = initializer(symbol);
    if (!init || !ts.isIdentifier(init)) break;
    symbol = checker.getSymbolAtLocation(init);
  }
  return symbol;
}

function scan(checker: ts.TypeChecker, field: ReturnType<typeof messageFields>, file: ts.SourceFile) {
  const classifiers: ts.FunctionLikeDeclaration[] = [];
  const violations: { location: string; fields: string[] }[] = [];
  function inspect(fn: ts.FunctionLikeDeclaration, body: ts.Node) {
    const reads = new Map<ts.Symbol | ts.Node, Set<string>>();
    const visited = new Set<ts.Node>();
    const traversed = new Set<ts.Node>();
    function record(owner: ts.Symbol | ts.Node | undefined, property: ts.Symbol | undefined, presence: boolean) {
      const member = field(property);
      if (!owner || !member || (member.name !== "kind" && !presence)) return;
      const keys = reads.get(owner) ?? new Set<string>();
      keys.add(member.name);
      reads.set(owner, keys);
    }

    function decision(node: ts.Node, presence = true) {
      const seen = presence ? visited : traversed;
      if (ts.isFunctionLike(node) || seen.has(node)) return;
      seen.add(node);
      if (ts.isBinaryExpression(node) && node.operatorToken.kind === ts.SyntaxKind.InKeyword &&
          ts.isStringLiteral(node.left)) {
        const object = checker.getTypeAtLocation(node.right);
        record(receiver(checker, node.right), object.getProperty(node.left.text), true);
        return;
      }
      if (ts.isPropertyAccessExpression(node) || ts.isElementAccessExpression(node)) {
        const key = ts.isPropertyAccessExpression(node)
          ? node.name.text
          : ts.isStringLiteral(node.argumentExpression) ? node.argumentExpression.text : undefined;
        if (key) {
          const object = checker.getNonNullableType(checker.getTypeAtLocation(node.expression));
          record(receiver(checker, node.expression), object.getProperty(key), presence);
        }
        decision(node.expression, key === "length");
        return;
      }
      if (ts.isIdentifier(node)) {
        const symbol = checker.getSymbolAtLocation(node);
        const init = initializer(symbol);
        if (init) decision(init, presence);
        const decl = symbol?.valueDeclaration;
        if (decl && ts.isBindingElement(decl) && ts.isObjectBindingPattern(decl.parent)) {
          const key = decl.propertyName ?? decl.name;
          if (ts.isIdentifier(key) || ts.isStringLiteral(key)) {
            const source = decl.parent.parent;
            const owner = ts.isVariableDeclaration(source) && source.initializer
              ? receiver(checker, source.initializer)
              : source;
            record(owner, checker.getTypeAtLocation(source).getProperty(key.text), presence);
          }
        }
      }
      ts.forEachChild(node, decision);
    }

    function visit(node: ts.Node) {
      if (ts.isFunctionLike(node)) return;
      if (ts.isReturnStatement(node) && node.expression) decision(node.expression);
      if (ts.isIfStatement(node) || ts.isSwitchStatement(node)) decision(node.expression);
      ts.forEachChild(node, visit);
    }

    if (ts.isBlock(body)) visit(body);
    else decision(body);
    for (const keys of reads.values()) {
      if (!keys.has("kind")) continue;
      classifiers.push(fn);
      if (keys.size > 1) {
        const { line } = file.getLineAndCharacterOfPosition(fn.getStart(file));
        violations.push({ location: file.fileName + ":" + (line + 1), fields: [...keys].sort() });
      }
    }
  }

  function walk(node: ts.Node) {
    if (ts.isFunctionLike(node) && "body" in node && node.body && classifier(checker, node)) {
      inspect(node, node.body);
    }
    ts.forEachChild(node, walk);
  }
  walk(file);
  return { classifiers, violations };
}

it("dispatches on Message.kind independently of optional payloads", { timeout: VITEST_REPOSITORY_SCAN_TIMEOUT_MS }, () => {
  const { program, files, file, seed } = classifierProgram();
  const checker = program.getTypeChecker();
  const field = messageFields(checker, file(join(denSourceRoot, "api/types.ts")));
  expect(program.getSemanticDiagnostics(file(seed)).map(d => d.messageText)).toEqual([]);
  const seeded = scan(checker, field, file(seed));
  expect(seeded.classifiers).toHaveLength(6);
  expect(seeded.violations.map(item => item.fields)).toEqual([
    ["kind", "tool_result"], ["kind", "tool_result"], ["kind", "tool_calls"], ["kind", "tool_result"],
  ]);

  const results = files.filter(source => source.rel !== "api/types.ts" && !source.rel.endsWith(".generated.ts"))
    .map(source => scan(checker, field, file(source.path)));
  const governed = requireNonEmpty("Message classifiers", results.flatMap(result => result.classifiers));
  const dispatch = file(join(denSourceRoot, "chat/transcript/projection/message-presentation.ts"));
  expect(governed.some(fn => fn.getSourceFile() === dispatch &&
    ts.isFunctionDeclaration(fn) && fn.name?.text === "messagePresentation")).toBe(true);
  expect(results.flatMap(result => result.violations)).toEqual([]);
});
