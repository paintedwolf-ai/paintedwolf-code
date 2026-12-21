import path from "node:path";
import ts from "typescript";

const registryCache = new WeakMap();

export function getVocabRegistry(program, denSrcRoot) {
  let cached = registryCache.get(program);
  if (cached) return cached;
  cached = discoverGeneratedUnionTypes(program, program.getTypeChecker(), denSrcRoot);
  registryCache.set(program, cached);
  return cached;
}

export function discoverGeneratedUnionTypes(program, checker, denSrcRoot) {
  const byName = new Map();

  for (const sf of program.getSourceFiles()) {
    const rel = toRelPath(denSrcRoot, sf.fileName);
    if (!isGeneratedDefinitionFile(rel)) continue;
    ts.forEachChild(sf, (node) => {
      if (!ts.isTypeAliasDeclaration(node)) return;
      if (!hasExportModifier(node)) return;
      const type = checker.getTypeAtLocation(node);
      const members = extractClosedStringUnion(type);
      if (!members || members.length < 2) return;
      registerUnion(byName, node.name.text, members);
    });
  }

  const unions = [...byName.values()].sort((a, b) =>
    a.name < b.name ? -1 : a.name > b.name ? 1 : 0,
  );
  return { unions, byName, program };
}

export function isGeneratedDefinitionFile(rel) {
  return rel === "api/types.ts" || rel.endsWith(".generated.ts");
}

export function isScannedDenFile(denSrcRoot, absPath) {
  const rel = toRelPath(denSrcRoot, absPath);
  if (rel.startsWith("..") || rel.includes("/node_modules/")) return false;
  if (isGeneratedDefinitionFile(rel)) return false;
  if (rel.startsWith("test/") || /\.(?:test|spec)\.[^.]+$/.test(rel)) return false;
  return rel.endsWith(".ts") || rel.endsWith(".tsx");
}

export function toRelPath(root, absPath) {
  return path.relative(root, absPath).split(path.sep).join("/");
}

export function matchVocabTSExpr(program, registry, denSrcRoot, tsExpr) {
  const checker = program.getTypeChecker();
  const unwrapped = unwrapTSExpr(tsExpr);
  const sym = checker.getSymbolAtLocation(unwrapped);

  if (sym) {
    const declaredType = checker.getTypeOfSymbolAtLocation(sym, unwrapped);
    const direct = matchFromAliasOrOrigin(
      checker,
      registry,
      denSrcRoot,
      declaredType,
      sym,
      unwrapped,
      new Set(),
    );
    if (direct) return direct;
  }

  const flowType = checker.getTypeAtLocation(unwrapped);
  return matchFromAliasOrOrigin(
    checker,
    registry,
    denSrcRoot,
    flowType,
    sym,
    unwrapped,
    new Set(),
  );
}

export function isLocalNonMemberSentinel(program, tsExpr, vocab, literal) {
  if (vocab.members.has(literal)) return false;
  const checker = program.getTypeChecker();
  const unwrapped = unwrapTSExpr(tsExpr);
  const sym = checker.getSymbolAtLocation(unwrapped);
  const type = sym
    ? checker.getTypeOfSymbolAtLocation(sym, unwrapped)
    : checker.getTypeAtLocation(unwrapped);
  const nonNullable = type.getNonNullableType();
  if (!nonNullable.isUnion()) return false;
  return nonNullable.types.some((part) => part.isStringLiteral() && part.value === literal);
}

export function resolvedMemberValue(checker, tsExpr, vocab) {
  const lit = nonEmptyTSStringLiteral(tsExpr);
  if (lit !== undefined && vocab.members.has(lit)) return lit;
  const type = checker.getTypeAtLocation(tsExpr);
  if (type.isStringLiteral() && vocab.members.has(type.value)) {
    return type.value;
  }
  return undefined;
}

export function nonEmptyTSStringLiteral(tsExpr) {
  const current = unwrapTSExpr(tsExpr);
  if (
    (ts.isStringLiteral(current) || ts.isNoSubstitutionTemplateLiteral(current)) &&
    current.text !== ""
  ) {
    return current.text;
  }
  return undefined;
}

function matchFromAliasOrOrigin(
  checker,
  registry,
  denSrcRoot,
  type,
  sym,
  expr,
  visitedInitSymbols,
) {
  const nonNullable = type.getNonNullableType();
  const aliasSym = nonNullable.aliasSymbol;
  if (aliasSym) {
    const aliasName = aliasSym.getName();
    if (symbolDeclaredInGenerated(denSrcRoot, aliasSym)) {
      return registry.byName.get(aliasName);
    }
    return namedGeneratedUnionInSymbol(checker, registry, denSrcRoot, aliasSym, new Set());
  }

  if (!isClosedStringOrUnion(nonNullable)) return undefined;

  if (sym) {
    const explicit = namedGeneratedUnionInSymbol(checker, registry, denSrcRoot, sym, new Set());
    if (explicit) return explicit;
    const fromInit = symbolInitializedFromGenerated(
      checker,
      registry,
      denSrcRoot,
      sym,
      visitedInitSymbols,
    );
    if (fromInit) return fromInit;
  }

  if (ts.isCallExpression(expr)) {
    const sig = checker.getResolvedSignature(expr);
    const decl = sig?.getDeclaration();
    if (decl && (ts.isFunctionLike(decl) || ts.isCallSignatureDeclaration(decl)) && decl.type) {
      const explicit = namedGeneratedUnionInTypeNode(checker, registry, denSrcRoot, decl.type, new Set());
      if (explicit) return explicit;
    }
  }

  if (ts.isElementAccessExpression(expr) && expr.argumentExpression) {
    const arg = unwrapTSExpr(expr.argumentExpression);
    if (ts.isStringLiteral(arg) || ts.isNoSubstitutionTemplateLiteral(arg)) {
      const objType = checker.getTypeAtLocation(expr.expression).getNonNullableType();
      const propSym = objType.getProperty(arg.text);
      if (propSym) {
        const explicit = namedGeneratedUnionInSymbol(checker, registry, denSrcRoot, propSym, new Set());
        if (explicit) return explicit;
      }
    }
  }

  return undefined;
}

function symbolInitializedFromGenerated(
  checker,
  registry,
  denSrcRoot,
  sym,
  visitedInitSymbols,
) {
  if (visitedInitSymbols.has(sym)) return undefined;
  visitedInitSymbols.add(sym);

  for (const decl of sym.getDeclarations() ?? []) {
    if (ts.isVariableDeclaration(decl) && decl.initializer) {
      const init = unwrapTSExpr(decl.initializer);
      const initSym = checker.getSymbolAtLocation(init);
      const initType = initSym
        ? checker.getTypeOfSymbolAtLocation(initSym, init)
        : checker.getTypeAtLocation(init);
      const matched = matchFromAliasOrOrigin(
        checker,
        registry,
        denSrcRoot,
        initType,
        initSym,
        init,
        visitedInitSymbols,
      );
      if (matched) return matched;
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
          if (propSym) {
            const explicit = namedGeneratedUnionInSymbol(checker, registry, denSrcRoot, propSym, new Set());
            if (explicit) return explicit;
          }
        }
      }
    }
  }
  return undefined;
}

function namedGeneratedUnionInSymbol(checker, registry, denSrcRoot, sym, visitedSymbols) {
  const resolved = sym.flags & ts.SymbolFlags.Alias ? checker.getAliasedSymbol(sym) : sym;
  if (visitedSymbols.has(resolved)) return undefined;
  visitedSymbols.add(resolved);

  if (symbolDeclaredInGenerated(denSrcRoot, resolved)) {
    const direct = registry.byName.get(resolved.getName());
    if (direct) return direct;
  }

  for (const decl of resolved.getDeclarations() ?? []) {
    if (
      (ts.isPropertySignature(decl) ||
        ts.isPropertyDeclaration(decl) ||
        ts.isParameter(decl) ||
        ts.isVariableDeclaration(decl) ||
        ts.isTypeAliasDeclaration(decl)) &&
      decl.type
    ) {
      const found = namedGeneratedUnionInTypeNode(checker, registry, denSrcRoot, decl.type, visitedSymbols);
      if (found) return found;
    }
  }
  return undefined;
}

export function namedGeneratedUnionInTypeNode(checker, registry, denSrcRoot, node, visitedSymbols) {
  if (ts.isParenthesizedTypeNode(node)) {
    return namedGeneratedUnionInTypeNode(checker, registry, denSrcRoot, node.type, visitedSymbols);
  }
  if (ts.isUnionTypeNode(node)) {
    for (const part of node.types) {
      if (
        part.kind === ts.SyntaxKind.UndefinedKeyword ||
        (ts.isLiteralTypeNode(part) && part.literal.kind === ts.SyntaxKind.NullKeyword)
      ) {
        continue;
      }
      const found = namedGeneratedUnionInTypeNode(checker, registry, denSrcRoot, part, visitedSymbols);
      if (found) return found;
    }
    return undefined;
  }
  if (ts.isTypeReferenceNode(node)) {
    const refSym = checker.getSymbolAtLocation(node.typeName);
    if (refSym) {
      const found = namedGeneratedUnionInSymbol(checker, registry, denSrcRoot, refSym, visitedSymbols);
      if (found) return found;
      const projArg = defaultLibProjectionSourceArg(checker, registry.program, refSym, node.typeArguments);
      if (projArg) {
        return namedGeneratedUnionInTypeNode(checker, registry, denSrcRoot, projArg, visitedSymbols);
      }
    }
  }
  if (ts.isIndexedAccessTypeNode(node)) {
    if (ts.isLiteralTypeNode(node.indexType) && ts.isStringLiteral(node.indexType.literal)) {
      const objType = checker.getTypeFromTypeNode(node.objectType).getNonNullableType();
      const propSym = objType.getProperty(node.indexType.literal.text);
      if (propSym) {
        return namedGeneratedUnionInSymbol(checker, registry, denSrcRoot, propSym, visitedSymbols);
      }
    }
    if (node.indexType.kind === ts.SyntaxKind.NumberKeyword) {
      const elemType = checker.getTypeFromTypeNode(node).getNonNullableType();
      if (elemType.aliasSymbol && symbolDeclaredInGenerated(denSrcRoot, elemType.aliasSymbol)) {
        return registry.byName.get(elemType.aliasSymbol.getName());
      }
    }
  }
  return undefined;
}

const DEFAULT_LIB_UNION_PROJECTIONS = new Map([
  ["Exclude", { arity: 2, sourceArg: 0 }],
  ["Extract", { arity: 2, sourceArg: 0 }],
  ["NonNullable", { arity: 1, sourceArg: 0 }],
]);

function defaultLibProjectionSourceArg(checker, program, sym, typeArguments) {
  if (!program || !typeArguments || typeArguments.length === 0) return undefined;
  const resolved = sym.flags & ts.SymbolFlags.Alias ? checker.getAliasedSymbol(sym) : sym;
  const spec = DEFAULT_LIB_UNION_PROJECTIONS.get(resolved.getName());
  if (!spec || typeArguments.length !== spec.arity) return undefined;
  const decls = resolved.getDeclarations();
  if (!decls || decls.length === 0) return undefined;
  if (!decls.every((decl) => program.isSourceFileDefaultLibrary(decl.getSourceFile()))) {
    return undefined;
  }
  return typeArguments[spec.sourceArg];
}

function symbolDeclaredInGenerated(denSrcRoot, sym) {
  for (const decl of sym.getDeclarations() ?? []) {
    if (isGeneratedDefinitionFile(toRelPath(denSrcRoot, decl.getSourceFile().fileName))) {
      return true;
    }
  }
  return false;
}

function unwrapTSExpr(expr) {
  let current = expr;
  while (ts.isParenthesizedExpression(current) || ts.isNonNullExpression(current)) {
    current = current.expression;
  }
  return current;
}

function extractStringLiteralValues(type) {
  const nonNullable = type.getNonNullableType();
  if (nonNullable.isStringLiteral() && nonNullable.value !== "") {
    return [nonNullable.value];
  }
  return extractClosedStringUnion(nonNullable);
}

function isClosedStringOrUnion(type) {
  return extractStringLiteralValues(type) !== undefined;
}

function extractClosedStringUnion(type) {
  const nonNullable = type.getNonNullableType();
  if (!nonNullable.isUnion()) return undefined;
  const values = [];
  for (const part of nonNullable.types) {
    if (!part.isStringLiteral() || part.value === "") return undefined;
    values.push(part.value);
  }
  const unique = [...new Set(values)].sort();
  return unique.length >= 2 ? unique : undefined;
}

function registerUnion(byName, name, sortedMembers) {
  if (byName.has(name)) return;
  const entry = { name, members: new Set(sortedMembers), sortedMembers };
  byName.set(name, entry);
}

function hasExportModifier(node) {
  return Boolean(ts.getModifiers(node)?.some((m) => m.kind === ts.SyntaxKind.ExportKeyword));
}
