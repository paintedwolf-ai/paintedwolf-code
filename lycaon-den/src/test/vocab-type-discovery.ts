import { join, relative, resolve, sep } from "node:path";
import * as ts from "typescript";
import { loadSourceCorpus, requireNonEmpty } from "./source-corpus.ts";

export type VocabUnion = {
  readonly name: string;
  readonly members: ReadonlySet<string>;
  readonly sortedMembers: readonly string[];
};

export type VocabUnionRegistry = {
  readonly unions: readonly VocabUnion[];
  readonly byName: ReadonlyMap<string, VocabUnion>;
  readonly bySignature: ReadonlyMap<string, VocabUnion>;
};

export type VocabProgramAnalysis = {
  readonly root: string;
  readonly program: ts.Program;
  readonly checker: ts.TypeChecker;
  readonly registry: VocabUnionRegistry;
};

export function denSrcRoot(): string {
  return join(import.meta.dirname, "..");
}

export function createVocabProgramAnalysis(srcRoot: string): VocabProgramAnalysis {
  const normalizedRoot = resolve(srcRoot);
  const corpus = loadSourceCorpus(normalizedRoot, {
    extensions: [".ts", ".tsx"],
    excludeTests: true,
  });
  requireNonEmpty("TypeScript production sources", corpus.files);

  const filePaths = corpus.files.map((file) => file.path);
  const compilerOptions: ts.CompilerOptions = {
    target: ts.ScriptTarget.ES2022,
    module: ts.ModuleKind.ESNext,
    moduleResolution: ts.ModuleResolutionKind.Bundler,
    jsx: ts.JsxEmit.Preserve,
    strict: true,
    noEmit: true,
    skipLibCheck: true,
    allowImportingTsExtensions: true,
  };
  const program = ts.createProgram(filePaths, compilerOptions);
  const checker = program.getTypeChecker();
  const registry = discoverGeneratedUnionTypes(normalizedRoot, program, checker);
  requireNonEmpty("discovered generated union types", registry.unions);
  return { root: normalizedRoot, program, checker, registry };
}

export function discoverGeneratedUnionTypes(
  srcRoot: string,
  program: ts.Program,
  checker: ts.TypeChecker,
): VocabUnionRegistry {
  const byName = new Map<string, VocabUnion>();
  const bySignature = new Map<string, VocabUnion>();

  for (const sf of program.getSourceFiles()) {
    const rel = toRelPath(srcRoot, sf.fileName);
    if (!isGeneratedDefinitionFile(rel)) continue;
    ts.forEachChild(sf, (node) => {
      if (!ts.isTypeAliasDeclaration(node)) return;
      if (!hasExportModifier(node)) return;
      const type = checker.getTypeAtLocation(node);
      const members = extractClosedStringUnion(type);
      if (!members || members.length < 2) return;
      registerUnion(byName, bySignature, node.name.text, members);
    });
  }

  const unions = [...byName.values()].sort((a, b) =>
    a.name < b.name ? -1 : a.name > b.name ? 1 : 0,
  );
  return { unions, byName, bySignature };
}

export function matchVocabType(
  registry: VocabUnionRegistry,
  type: ts.Type,
): VocabUnion | undefined {
  const nonNullable = type.getNonNullableType();
  const aliasName = nonNullable.aliasSymbol?.getName();
  if (aliasName) {
    const direct = registry.byName.get(aliasName);
    if (direct) return direct;
  }
  const members = extractClosedStringUnion(nonNullable);
  if (!members || members.length < 2) return undefined;
  return registry.bySignature.get(signatureOf(members));
}

export function resolvedMemberValue(
  checker: ts.TypeChecker,
  expr: ts.Expression,
  vocab: VocabUnion,
): string | undefined {
  const lit = nonEmptyStringLiteral(expr);
  if (lit !== undefined && vocab.members.has(lit)) return lit;
  const type = checker.getTypeAtLocation(expr);
  if (type.isStringLiteral() && vocab.members.has(type.value)) {
    return type.value;
  }
  return undefined;
}

export function nonEmptyStringLiteral(expr: ts.Expression): string | undefined {
  let current = expr;
  while (ts.isParenthesizedExpression(current)) {
    current = current.expression;
  }
  if (
    (ts.isStringLiteral(current) || ts.isNoSubstitutionTemplateLiteral(current)) &&
    current.text !== ""
  ) {
    return current.text;
  }
  return undefined;
}

export function isScannedProductionFile(rel: string): boolean {
  if (rel.startsWith("..") || rel.includes("/node_modules/")) return false;
  if (isGeneratedDefinitionFile(rel)) return false;
  if (rel.startsWith("test/") || /\.(?:test|spec)\.[^.]+$/.test(rel)) return false;
  return rel.endsWith(".ts") || rel.endsWith(".tsx");
}

export function toRelPath(root: string, absPath: string): string {
  return relative(root, absPath).split(sep).join("/");
}

export function signatureOf(sortedMembers: readonly string[]): string {
  return JSON.stringify(sortedMembers);
}

function isGeneratedDefinitionFile(rel: string): boolean {
  return rel === "api/types.ts" || rel.endsWith(".generated.ts");
}

function extractClosedStringUnion(type: ts.Type): string[] | undefined {
  const nonNullable = type.getNonNullableType();
  if (!nonNullable.isUnion()) return undefined;
  const values: string[] = [];
  for (const part of nonNullable.types) {
    if (!part.isStringLiteral() || part.value === "") return undefined;
    values.push(part.value);
  }
  const unique = [...new Set(values)].sort();
  return unique.length >= 2 ? unique : undefined;
}

function registerUnion(
  byName: Map<string, VocabUnion>,
  bySignature: Map<string, VocabUnion>,
  name: string,
  sortedMembers: readonly string[],
): void {
  if (byName.has(name)) return;
  const entry: VocabUnion = { name, members: new Set(sortedMembers), sortedMembers };
  byName.set(name, entry);
  const sig = signatureOf(sortedMembers);
  if (!bySignature.has(sig)) bySignature.set(sig, entry);
}

function hasExportModifier(node: ts.HasModifiers): boolean {
  return Boolean(
    ts.getModifiers(node)?.some((m) => m.kind === ts.SyntaxKind.ExportKeyword),
  );
}
