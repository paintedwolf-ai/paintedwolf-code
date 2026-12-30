import { importBindingMap, importMap, isFunctionExpression, isSolidPrimitive, resolveVariable } from "./ast.js";

const COMPUTATION_FACTORIES = new Set(["createComputed", "createEffect", "createMemo", "createRenderEffect"]);

export default {
  meta: {
    type: "problem",
    docs: { description: "JSX callbacks create no owner-bound computations." },
    schema: [],
    messages: {
      computation: "A JSX callback runs without a reactive owner. Create this in the component body, or use reactive JSX props.",
    },
  },
  create(context) {
    let imports = new Map();
    let bindings = new Map();
    // List callbacks run under an item scope; KeyedIndex renders its children inside For.
    const ownsAnItemScope = (container) => {
      const element = container.parent;
      if (element.type !== "JSXElement" || element.openingElement.name.type !== "JSXIdentifier") return false;
      const tag = element.openingElement.name.name;
      if (tag === "KeyedIndex") return imports.get(tag)?.endsWith("/keyed-index.tsx") === true;
      return (tag === "For" || tag === "Index") && isSolidPrimitive(tag, imports);
    };
    const isSolidComputationFactory = (callee) => {
      if (callee.type !== "Identifier") return false;
      const binding = bindings.get(callee.name);
      if (binding) {
        if (binding.source !== "solid-js" || !COMPUTATION_FACTORIES.has(binding.imported)) return false;
        const resolved = resolveVariable(context.sourceCode, callee, callee.name);
        if (resolved && resolved.defs.length > 0 && resolved.defs.every((def) => def.type !== "ImportBinding")) {
          return false;
        }
        return true;
      }
      if (!COMPUTATION_FACTORIES.has(callee.name)) return false;
      const resolved = resolveVariable(context.sourceCode, callee, callee.name);
      return !resolved || resolved.defs.length === 0;
    };
    return {
      Program(node) {
        imports = importMap(node);
        bindings = importBindingMap(node);
      },
      CallExpression(node) {
        if (!isSolidComputationFactory(node.callee)) return;
        for (let ancestor = node.parent; ancestor; ancestor = ancestor.parent) {
          if (!isFunctionExpression(ancestor) || ancestor.parent.type !== "JSXExpressionContainer") continue;
          if (!ownsAnItemScope(ancestor.parent)) context.report({ node, messageId: "computation" });
          return;
        }
      },
    };
  },
};

const FIXTURE = `
  import { createMemo, createMemo as memo, For, Show } from "solid-js";
  declare const rows: () => string[];
`;

export const cases = [
  { code: "<Show when={rows()}>{() => { const count = createMemo(() => rows().length); return <span>{count()}</span>; }}</Show>;", errors: 1 },
  { code: "<Show when={rows()}>{() => { const count = memo(() => rows().length); return <span>{count()}</span>; }}</Show>;", errors: 1 },
  { code: "<button onClick={() => { createMemo(() => rows().length); }} />;", errors: 1 },
  { code: "function F() { const createMemo = (fn: () => number) => fn; return <Show when={rows()}>{() => <span>{createMemo(() => rows().length)()}</span>}</Show>; }", errors: 0 },
  { code: "<For each={rows()}>{(row) => { const upper = createMemo(() => row.toUpperCase()); return <span>{upper()}</span>; }}</For>;", errors: 0 },
  { code: "const count = createMemo(() => rows().length); <span>{count()}</span>;", errors: 0 },
].map((entry) => ({ ...entry, file: "src/components/primitives/DenCheckbox.tsx", code: FIXTURE + entry.code }));
