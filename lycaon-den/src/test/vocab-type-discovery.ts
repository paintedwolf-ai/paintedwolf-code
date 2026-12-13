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

export function matchVocabExpression(
  analysis: VocabProgramAnalysis,
  expr: ts.Expression,
): VocabUnion | undefined {
  const { checker, registry, root } = analysis;
  const unwrapped = unwrapExpr(expr);
  const sym = checker.getSymbolAtLocation(unwrapped);

  // Prefer the un-narrowed declared type of the symbol so control-flow
  // narrowing (e.g. after `if (k === "a")`) preserves original union identity.
  if (sym) {
    const declaredType = checker.getTypeOfSymbolAtLocation(sym, unwrapped);
    const direct = matchFromAliasOrOrigin(checker, registry, root, declaredType, sym, unwrapped, 0);
    if (direct) return direct;
  }

  const flowType = checker.getTypeAtLocation(unwrapped);
  return matchFromAliasOrOrigin(checker, registry, root, flowType, sym, unwrapped, 0);
}

function matchFromAliasOrOrigin(
  checker: ts.TypeChecker,
  registry: VocabUnionRegistry,
  root: string,
  type: ts.Type,
  sym: ts.Symbol | undefined,
  expr: ts.Expression,
  depth: number,
): VocabUnion | undefined {
  if (depth > 4) return undefined;
  const nonNullable = type.getNonNullableType();
  const aliasSym = nonNullable.aliasSymbol;
  if (aliasSym) {
    const aliasName = aliasSym.getName();
    if (symbolDeclaredInGenerated(root, aliasSym)) {
      return registry.byName.get(aliasName);
    }
    // A local type alias (e.g. `type SortDirection = "asc" | "desc"`) is only
    // a generated union if its RHS references a generated union type.
    const namedFromAlias = namedGeneratedUnionInSymbol(checker, registry, root, aliasSym);
    if (namedFromAlias) return namedFromAlias;
    return undefined;
  }

  const members = extractClosedStringUnion(nonNullable);
  if (!members || members.length < 2) return undefined;

  if (sym) {
    const explicit = namedGeneratedUnionInSymbol(checker, registry, root, sym);
    if (explicit) return explicit;
    if (symbolDeclaredInGenerated(root, sym)) {
      return registry.bySignature.get(signatureOf(members));
    }
    if (symbolInitializedFromGenerated(checker, registry, root, sym, depth)) {
      return registry.bySignature.get(signatureOf(members));
    }
  }

  if (ts.isCallExpression(expr)) {
    const sig = checker.getResolvedSignature(expr);
    const decl = sig?.getDeclaration();
    if (decl && (ts.isFunctionLike(decl) || ts.isCallSignatureDeclaration(decl)) && decl.type) {
      const explicit = namedGeneratedUnionInTypeNode(checker, registry, root, decl.type);
      if (explicit) return explicit;
    }
    if (decl && isGeneratedDefinitionFile(toRelPath(root, decl.getSourceFile().fileName))) {
      return registry.bySignature.get(signatureOf(members));
    }
  }

  return undefined;
}

function symbolInitializedFromGenerated(
  checker: ts.TypeChecker,
  registry: VocabUnionRegistry,
  root: string,
  sym: ts.Symbol,
  depth: number,
): boolean {
  for (const decl of sym.getDeclarations() ?? []) {
    if (ts.isVariableDeclaration(decl) && decl.initializer) {
      const init = unwrapExpr(decl.initializer);
      const initSym = checker.getSymbolAtLocation(init);
      const initType = initSym
        ? checker.getTypeOfSymbolAtLocation(initSym, init)
        : checker.getTypeAtLocation(init);
      if (matchFromAliasOrOrigin(checker, registry, root, initType, initSym, init, depth + 1)) {
        return true;
      }
    }
    if (ts.isBindingElement(decl) && decl.parent && ts.isObjectBindingPattern(decl.parent)) {
      const parentDecl = decl.parent.parent;
      if (ts.isVariableDeclaration(parentDecl) && parentDecl.initializer) {
        const parentType = checker.getTypeAtLocation(parentDecl.initializer).getNonNullableType();
        const propName = decl.propertyName && ts.isIdentifier(decl.propertyName)
          ? decl.propertyName.text
          : ts.isIdentifier(decl.name)
            ? decl.name.text
            : undefined;
        if (propName) {
          const propSym = parentType.getProperty(propName);
          if (propSym && symbolDeclaredInGenerated(root, propSym)) return true;
        }
      }
    }
  }
  return false;
}

function namedGeneratedUnionInSymbol(
  checker: ts.TypeChecker,
  registry: VocabUnionRegistry,
  root: string,
  sym: ts.Symbol,
): VocabUnion | undefined {
  for (const decl of sym.getDeclarations() ?? []) {
    if (
      (ts.isPropertySignature(decl) ||
        ts.isPropertyDeclaration(decl) ||
        ts.isParameter(decl) ||
        ts.isVariableDeclaration(decl) ||
        ts.isTypeAliasDeclaration(decl)) &&
      decl.type
    ) {
      const found = namedGeneratedUnionInTypeNode(checker, registry, root, decl.type);
      if (found) return found;
    }
  }
  return undefined;
}

function namedGeneratedUnionInTypeNode(
  checker: ts.TypeChecker,
  registry: VocabUnionRegistry,
  root: string,
  node: ts.TypeNode,
): VocabUnion | undefined {
  if (ts.isParenthesizedTypeNode(node)) {
    return namedGeneratedUnionInTypeNode(checker, registry, root, node.type);
  }
  if (ts.isUnionTypeNode(node)) {
    for (const part of node.types) {
      if (
        part.kind === ts.SyntaxKind.UndefinedKeyword ||
        (ts.isLiteralTypeNode(part) && part.literal.kind === ts.SyntaxKind.NullKeyword)
      ) {
        continue;
      }
      const found = namedGeneratedUnionInTypeNode(checker, registry, root, part);
      if (found) return found;
    }
    return undefined;
  }
  if (ts.isTypeReferenceNode(node)) {
    const refSym = checker.getSymbolAtLocation(node.typeName);
    if (refSym) {
      const resolved = refSym.flags & ts.SymbolFlags.Alias ? checker.getAliasedSymbol(refSym) : refSym;
      if (symbolDeclaredInGenerated(root, resolved)) {
        const direct = registry.byName.get(resolved.getName());
        if (direct) return direct;
      }
    }
    if (node.typeArguments && node.typeArguments.length === 1) {
      const arg = node.typeArguments[0];
      if (arg) return namedGeneratedUnionInTypeNode(checker, registry, root, arg);
    }
  }
  if (ts.isIndexedAccessTypeNode(node)) {
    const t = checker.getTypeFromTypeNode(node).getNonNullableType();
    const members = extractClosedStringUnion(t);
    if (members && members.length >= 2) {
      const objType = checker.getTypeFromTypeNode(node.objectType).getNonNullableType();
      const objSym = objType.aliasSymbol ?? objType.getSymbol();
      if (objSym && symbolDeclaredInGenerated(root, objSym)) {
        return registry.bySignature.get(signatureOf(members));
      }
    }
  }
  return undefined;
}

function symbolDeclaredInGenerated(root: string, sym: ts.Symbol): boolean {
  for (const decl of sym.getDeclarations() ?? []) {
    if (isGeneratedDefinitionFile(toRelPath(root, decl.getSourceFile().fileName))) {
      return true;
    }
  }
  return false;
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
  const current = unwrapExpr(expr);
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

function unwrapExpr(expr: ts.Expression): ts.Expression {
  let current = expr;
  while (ts.isParenthesizedExpression(current) || ts.isNonNullExpression(current)) {
    current = current.expression;
  }
  return current;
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
