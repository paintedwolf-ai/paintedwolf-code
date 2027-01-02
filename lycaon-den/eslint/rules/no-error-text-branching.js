import path from "node:path";
import { resolveVariable } from "./ast.js";

const COMPARISONS = new Set(["===", "!==", "==", "!="]);
const FORBIDDEN_METHODS = new Set(["includes", "startsWith"]);
const NORMALIZING_METHODS = new Set(["toLowerCase", "toUpperCase", "trim"]);
const WRAPPERS = new Set(["TSNonNullExpression", "TSAsExpression", "TSSatisfiesExpression", "ChainExpression"]);

const EXEMPT_SITES = new Map([
  ["src/watches/watch-format.ts:formatHostWatchError", "deduplicates display prefix when formatting error title and message together"],
]);

const DEN_ROOT = path.resolve(import.meta.dirname, "../..");

function unwrap(node) {
  let current = node;
  while (current && WRAPPERS.has(current.type)) current = current.expression;
  return current;
}

function isEmptyStringLiteral(node) {
  const target = unwrap(node);
  return target?.type === "Literal" && typeof target.value === "string" && target.value.trim() === "";
}

function functionName(node) {
  if (node.id?.type === "Identifier") return node.id.name;
  const parent = node.parent;
  if (parent?.type === "VariableDeclarator" && parent.id?.type === "Identifier") return parent.id.name;
  if (parent?.type === "Property" && parent.key?.type === "Identifier") return parent.key.name;
  if (parent?.type === "MethodDefinition" && parent.key?.type === "Identifier") return parent.key.name;
  if (parent?.type === "AssignmentExpression" && parent.left?.type === "Identifier") return parent.left.name;
  return "<anonymous>";
}

function isErrorTypeName(name) {
  return name === "Error" || /(?:Error|Exception)$/.test(name);
}

function isErrorTyped(services, node) {
  if (!services?.program || !services.getTypeAtLocation) return false;
  try {
    const check = (type) => {
      if (!type) return false;
      if (type.aliasSymbol && isErrorTypeName(type.aliasSymbol.name)) return true;
      if (type.isUnion?.() || type.isIntersection?.()) {
        return type.types.some(check);
      }
      const symbol = type.getSymbol?.();
      if (symbol && isErrorTypeName(symbol.name)) return true;
      const bases = type.getBaseTypes?.() ?? [];
      return bases.some((base) => {
        const baseSym = base.getSymbol?.();
        return baseSym && isErrorTypeName(baseSym.name);
      });
    };
    return check(services.getTypeAtLocation(node));
  } catch {
    return false;
  }
}

function isUnknownOrAnyType(type) {
  const parts = type.isUnion?.() ? type.types : [type];
  // TypeScript TypeFlags.Any = 1, TypeFlags.Unknown = 2.
  return parts.some(
    (part) => ((part.flags ?? 0) & (1 | 2)) !== 0 || part.intrinsicName === "any" || part.intrinsicName === "unknown",
  );
}

function isKnownNonErrorType(services, node) {
  if (!services?.program || !services.getTypeAtLocation) return false;
  try {
    const type = services.getTypeAtLocation(node);
    if (isUnknownOrAnyType(type)) return false;
    return !isErrorTyped(services, node);
  } catch {
    return false;
  }
}

export default {
  meta: {
    type: "problem",
    docs: { description: "Branch on typed error kinds or codes, never on error message text." },
    schema: [],
    messages: {
      errorText: "Do not branch on error message text. Use a typed error class, error code, or structured kind instead.",
      staleExemption: "Exempt site {{site}} no longer branches on error text. Remove its exemption.",
    },
  },
  create(context) {
    const services = context.sourceCode.parserServices;
    const relFile = path.relative(DEN_ROOT, context.filename).split(path.sep).join("/");
    const scopes = [];
    const exempted = new Set();
    const catchVars = new Set();
    const taintedVars = new Set();

    const currentScope = () => scopes[scopes.length - 1];

    const isErrorReceiver = (node) => {
      const target = unwrap(node);
      if (!target) return false;
      if (target.type === "Identifier") {
        const variable = resolveVariable(context.sourceCode, target, target.name);
        if (variable && catchVars.has(variable)) return true;
        if (isErrorTyped(services, target)) return true;
        if (variable && variable.defs.length > 0 && isKnownNonErrorType(services, target)) {
          return false;
        }
        return /^(?:err|error|cause|[a-z][A-Za-z0-9]*Error|[a-z][A-Za-z0-9]*Err)$/.test(target.name);
      }
      return isErrorTyped(services, target);
    };

    const isErrorTextExpr = (node) => {
      const target = unwrap(node);
      if (!target) return false;
      if (target.type === "Identifier") {
        const variable = resolveVariable(context.sourceCode, target, target.name);
        return variable !== undefined && taintedVars.has(variable);
      }
      if (target.type === "MemberExpression" && !target.computed && target.property.type === "Identifier" && target.property.name === "message") {
        return isErrorReceiver(target.object);
      }
      if (target.type === "CallExpression") {
        const callee = unwrap(target.callee);
        if (
          callee?.type === "MemberExpression" &&
          !callee.computed &&
          callee.property.type === "Identifier" &&
          NORMALIZING_METHODS.has(callee.property.name) &&
          target.arguments.length === 0
        ) {
          return isErrorTextExpr(callee.object);
        }
        if (
          callee?.type === "Identifier" &&
          callee.name === "String" &&
          target.arguments.length === 1 &&
          isErrorReceiver(target.arguments[0])
        ) {
          return true;
        }
      }
      if (target.type === "ConditionalExpression") {
        return isErrorTextExpr(target.consequent) || isErrorTextExpr(target.alternate);
      }
      if (target.type === "LogicalExpression" && (target.operator === "??" || target.operator === "||")) {
        return isErrorTextExpr(target.left) || isErrorTextExpr(target.right);
      }
      return false;
    };

    const report = (node) => {
      const scope = currentScope();
      const site = `${relFile}:${scope?.name ?? "<module>"}`;
      if (EXEMPT_SITES.has(site)) {
        exempted.add(site);
        return;
      }
      context.report({ node, messageId: "errorText" });
    };

    const enterFunction = (node) => {
      scopes.push({ name: functionName(node) });
    };
    const exitFunction = () => {
      scopes.pop();
    };

    return {
      "Program:exit"(node) {
        for (const site of EXEMPT_SITES.keys()) {
          if (site.startsWith(`${relFile}:`) && !exempted.has(site)) {
            context.report({ node, messageId: "staleExemption", data: { site } });
          }
        }
      },
      FunctionDeclaration: enterFunction,
      "FunctionDeclaration:exit": exitFunction,
      FunctionExpression: enterFunction,
      "FunctionExpression:exit": exitFunction,
      ArrowFunctionExpression: enterFunction,
      "ArrowFunctionExpression:exit": exitFunction,
      CatchClause(node) {
        if (node.param?.type === "Identifier") {
          for (const v of context.sourceCode.getDeclaredVariables(node)) {
            if (v.name === node.param.name) catchVars.add(v);
          }
        }
      },
      VariableDeclarator(node) {
        if (node.id?.type === "Identifier" && node.init && isErrorTextExpr(node.init)) {
          for (const v of context.sourceCode.getDeclaredVariables(node)) {
            if (v.name === node.id.name) taintedVars.add(v);
          }
        }
      },
      AssignmentExpression(node) {
        if (node.operator === "=" && node.left?.type === "Identifier" && isErrorTextExpr(node.right)) {
          const variable = resolveVariable(context.sourceCode, node.left, node.left.name);
          if (variable) taintedVars.add(variable);
        }
      },
      BinaryExpression(node) {
        if (!COMPARISONS.has(node.operator)) return;
        if (isEmptyStringLiteral(node.left) || isEmptyStringLiteral(node.right)) return;
        if (isErrorTextExpr(node.left) || isErrorTextExpr(node.right)) {
          report(node);
        }
      },
      SwitchStatement(node) {
        if (isErrorTextExpr(node.discriminant)) {
          report(node.discriminant);
        }
      },
      CallExpression(node) {
        const callee = unwrap(node.callee);
        if (callee?.type !== "MemberExpression" || callee.computed || callee.property.type !== "Identifier") return;
        const method = callee.property.name;
        if (FORBIDDEN_METHODS.has(method) && isErrorTextExpr(callee.object)) {
          report(node);
        } else if (method === "test" && node.arguments.length === 1 && isErrorTextExpr(node.arguments[0])) {
          report(node);
        }
      },
    };
  },
};

const DECLARATIONS = `
  declare const err: Error & { code: string };
  declare const notice: { message: string };
  declare function work(): void;
`;

export const cases = [
  { code: 'export function f() { if (err.message === "missing") return 1; return 0; }', errors: 1 },
  { code: 'export function f() { const msg = err.message.toLowerCase(); if (msg.includes("timeout")) return 1; return 0; }', errors: 1 },
  { code: 'export function f() { if (err.message.startsWith("locked")) return 1; return 0; }', errors: 1 },
  { code: 'export function f() { if (/locked/.test(err.message)) return 1; return 0; }', errors: 1 },
  { code: 'export function f() { switch (err.message) { case "missing": return 1; default: return 0; } }', errors: 1 },
  { code: 'export function f() { try { work(); } catch (e) { if (String(e) === "missing") return 1; } return 0; }', errors: 1 },
  { code: 'export function f() { try { work(); } catch (e) { const inner = () => String(e) === "missing"; return inner() ? 1 : 0; } return 0; }', errors: 1 },
  { code: 'export function f() { const msg = err.message; const check = () => msg.includes("timeout"); return check() ? 1 : 0; }', errors: 1 },
  { code: 'export function f(err: unknown) { return String(err) === "x"; }', errors: 1 },
  { code: 'export function f(err: unknown) { return (err as { message: string }).message === "x"; }', errors: 1 },
  { code: 'export function f(x: Error & { code: string }) { return x.message === "missing"; }', errors: 1 },
  { code: 'type LoadError = { code: string } & { message: string }; export function f(x: LoadError) { return x.message === "missing"; }', errors: 1 },
  { code: 'export function f() { try { work(); } catch (e) { const inner = (e: { message: string }) => e.message === "ready"; return inner(notice) ? 1 : 0; } return 0; }', errors: 0 },
  { code: 'export function f() { const msg = err.message; const inner = () => { const msg = notice.message; return msg === "ready"; }; return inner() ? 1 : 0; }', errors: 0 },
  { code: 'export function f() { if (err.message !== "") return 1; return 0; }', errors: 0 },
  { code: 'export function f() { if (err.code === "not_found") return 1; return 0; }', errors: 0 },
  { code: 'export function f() { if (notice.message === "ready") return 1; return 0; }', errors: 0 },
].map((entry) => ({ ...entry, file: "src/api/http.ts", code: DECLARATIONS + entry.code })).concat([
  { file: "src/watches/watch-format.ts", code: "export function formatHostWatchError(err: Error) { return err.message.startsWith(\"x\") ? 1 : 0; }", errors: 0 },
  { file: "src/watches/watch-format.ts", code: "export function formatHostWatchError(err: Error) { return err.name; }", errors: 1 },
]);
