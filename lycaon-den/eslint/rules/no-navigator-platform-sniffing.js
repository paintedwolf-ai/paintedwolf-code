import path from "node:path";
import { staticPropertyName } from "./ast.js";
import { isScannedDenFile } from "./vocab-type-discovery.js";

const DEN_SRC_ROOT = path.resolve(import.meta.dirname, "../../src");
const FORBIDDEN_PROPERTIES = new Set(["userAgent", "platform", "userAgentData"]);
const NAVIGATOR_TYPE_NAMES = new Set(["Navigator", "WorkerNavigator"]);

function isDomNavigatorType(program, type, seen = new Set()) {
  if (!type || seen.has(type)) return false;
  seen.add(type);
  const nonNullable = type.getNonNullableType();
  if (nonNullable !== type) {
    return isDomNavigatorType(program, nonNullable, seen);
  }
  if (type.isUnionOrIntersection()) {
    return type.types.some((part) => isDomNavigatorType(program, part, seen));
  }
  const sym = type.getSymbol?.() ?? type.aliasSymbol;
  if (sym && NAVIGATOR_TYPE_NAMES.has(sym.getName())) {
    const decls = sym.getDeclarations?.() ?? [];
    if (decls.some((d) => program.isSourceFileDefaultLibrary(d.getSourceFile()))) {
      return true;
    }
  }
  const baseTypes = type.getBaseTypes?.() ?? [];
  return baseTypes.some((base) => isDomNavigatorType(program, base, seen));
}


export default {
  meta: {
    type: "problem",
    docs: {
      description:
        "Read the target platform from platform/runtime.ts (tauriPlatform) instead of sniffing DOM Navigator properties.",
    },
    schema: [],
    messages: {
      forbidden:
        'Do not read Navigator.{{property}} to infer platform identity; use tauriPlatform() from platform/runtime.ts.',
    },
  },
  create(context) {
    if (!isScannedDenFile(DEN_SRC_ROOT, context.filename)) return {};
    const services = context.sourceCode.parserServices;
    if (!services?.program || !services.esTreeNodeToTSNodeMap) return {};
    const checker = services.program.getTypeChecker();

    const checkNavigatorExpr = (estreeNode) => {
      const tsNode = services.esTreeNodeToTSNodeMap.get(estreeNode);
      if (!tsNode) return false;
      const type = checker.getTypeAtLocation(tsNode);
      return isDomNavigatorType(services.program, type);
    };

    return {
      MemberExpression(node) {
        const prop = staticPropertyName(node.property, node.computed);
        if (!prop || !FORBIDDEN_PROPERTIES.has(prop)) return;
        if (checkNavigatorExpr(node.object)) {
          context.report({ node: node.property, messageId: "forbidden", data: { property: prop } });
        }
      },
      ObjectPattern(node) {
        let isNav = checkNavigatorExpr(node);
        if (!isNav && node.parent?.type === "AssignmentExpression" && node.parent.left === node) {
          isNav = checkNavigatorExpr(node.parent.right);
        }
        if (!isNav) return;
        for (const prop of node.properties) {
          if (prop.type !== "Property") continue;
          const name = staticPropertyName(prop.key, prop.computed);
          if (name && FORBIDDEN_PROPERTIES.has(name)) {
            context.report({ node: prop.key, messageId: "forbidden", data: { property: name } });
          }
        }
      },
    };
  },
};

export const cases = [
  {
    file: "src/platform/runtime.ts",
    code: `export const ua = () => navigator.userAgent;`,
    errors: 1,
  },
  {
    file: "src/platform/runtime.ts",
    code: `export const plat = () => navigator.platform; export const data = () => (navigator as Navigator & { userAgentData?: unknown }).userAgentData;`,
    errors: 2,
  },
  {
    file: "src/platform/runtime.ts",
    code: `export const aliased = () => { const nav = navigator; return nav.userAgent; };`,
    errors: 1,
  },
  {
    file: "src/platform/runtime.ts",
    code: `export const destructured = () => { const { userAgent, platform } = navigator; return userAgent + platform; };`,
    errors: 2,
  },
  {
    file: "src/platform/runtime.ts",
    code: `export const shadow = () => { const navigator = { userAgent: "x", platform: "y" }; return navigator.userAgent + navigator.platform; };`,
    errors: 0,
  },
  {
    file: "src/platform/runtime.ts",
    code: `export const quotedDestructure = () => { const { "platform": p } = navigator; return p; };`,
    errors: 1,
  },
  {
    file: "src/platform/runtime.ts",
    code: `export const quotedAssign = () => { let ua = ""; ({ "userAgent": ua } = navigator); return ua; };`,
    errors: 1,
  },
  {
    file: "src/platform/runtime.ts",
    code: `export const bracketRead = () => navigator["platform"];`,
    errors: 1,
  },
  {
    file: "src/platform/runtime.ts",
    code: `export const localQuoted = () => { const obj = { platform: "linux" }; const { "platform": p } = obj; return p; };`,
    errors: 0,
  },
  {
    file: "src/platform/runtime.ts",
    code: `export const locks = () => navigator.locks;`,
    errors: 0,
  },
];
