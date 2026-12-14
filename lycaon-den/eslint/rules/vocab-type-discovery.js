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
  const bySignature = new Map();

  for (const sf of program.getSourceFiles()) {
    const rel = toRelPath(denSrcRoot, sf.fileName);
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

  const members = extractClosedStringUnion(nonNullable);
  if (!members || members.length < 2) return undefined;

  if (sym) {
    const explicit = namedGeneratedUnionInSymbol(checker, registry, denSrcRoot, sym, new Set());
    if (explicit) return explicit;
    if (symbolDeclaredInGenerated(denSrcRoot, sym)) {
      return uniqueSignatureMatch(registry, members);
    }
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
    if (decl && isGeneratedDefinitionFile(toRelPath(denSrcRoot, decl.getSourceFile().fileName))) {
      return uniqueSignatureMatch(registry, members);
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
            if (symbolDeclaredInGenerated(denSrcRoot, propSym)) {
              const propType = checker.getTypeOfSymbolAtLocation(propSym, decl);
              const propMembers = extractClosedStringUnion(propType);
              if (propMembers) return uniqueSignatureMatch(registry, propMembers);
            }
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

function namedGeneratedUnionInTypeNode(checker, registry, denSrcRoot, node, visitedSymbols) {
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
    }
    if (node.typeArguments && node.typeArguments.length === 1) {
      return namedGeneratedUnionInTypeNode(checker, registry, denSrcRoot, node.typeArguments[0], visitedSymbols);
    }
  }
  if (ts.isIndexedAccessTypeNode(node)) {
    const schemaName = extractComponentsSchemaIndexName(node);
    if (schemaName) {
      const direct = registry.byName.get(schemaName);
      if (direct) return direct;
    }
    const t = checker.getTypeFromTypeNode(node).getNonNullableType();
    const members = extractClosedStringUnion(t);
    if (members && members.length >= 2) {
      const objType = checker.getTypeFromTypeNode(node.objectType).getNonNullableType();
      const objSym = objType.aliasSymbol ?? objType.getSymbol();
      if (objSym && symbolDeclaredInGenerated(denSrcRoot, objSym)) {
        return uniqueSignatureMatch(registry, members);
      }
    }
  }
  return undefined;
}

function extractComponentsSchemaIndexName(node) {
  if (!ts.isLiteralTypeNode(node.indexType) || !ts.isStringLiteral(node.indexType.literal)) {
    return undefined;
  }
  if (!ts.isIndexedAccessTypeNode(node.objectType)) return undefined;
  const mid = node.objectType;
  if (
    !ts.isLiteralTypeNode(mid.indexType) ||
    !ts.isStringLiteral(mid.indexType.literal) ||
    mid.indexType.literal.text !== "schemas"
  ) {
    return undefined;
  }
  if (
    ts.isTypeReferenceNode(mid.objectType) &&
    ts.isIdentifier(mid.objectType.typeName) &&
    mid.objectType.typeName.text === "components"
  ) {
    return node.indexType.literal.text;
  }
  return undefined;
}

function uniqueSignatureMatch(registry, sortedMembers) {
  const candidates = registry.bySignature.get(JSON.stringify(sortedMembers));
  if (!candidates || candidates.length !== 1) return undefined;
  return candidates[0];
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

function registerUnion(byName, bySignature, name, sortedMembers) {
  if (byName.has(name)) return;
  const entry = { name, members: new Set(sortedMembers), sortedMembers };
  byName.set(name, entry);
  const sig = JSON.stringify(sortedMembers);
  const list = bySignature.get(sig);
  if (list) list.push(entry);
  else bySignature.set(sig, [entry]);
}

function hasExportModifier(node) {
  return Boolean(ts.getModifiers(node)?.some((m) => m.kind === ts.SyntaxKind.ExportKeyword));
}
