import {
  importMap,
  isSolidPrimitive,
  jsxAttribute,
  jsxBooleanAttr,
  resolveVariable,
  staticPropertyName,
} from "./ast.js";

export default {
  meta: {
    type: "problem",
    docs: { description: "A settings draft is never a keyed subtree identity." },
    schema: [],
    messages: {
      keyed: "A settings edit replaces its draft object, so keying on it remounts the form. Use ShowLatest or a stable subject identity.",
    },
  },
  create(context) {
    let imports = new Map();
    const draftVars = new Set();
    const accessorVars = new Set();
    const keyedOpenings = [];
    const isSettingsDraftCall = (node) =>
      node.type === "CallExpression" &&
      node.callee.type === "Identifier" &&
      imports.get(node.callee.name)?.endsWith("/settings-draft.ts");
    const isDraftRef = (node) => {
      if (node.type !== "Identifier") return false;
      const variable = resolveVariable(context.sourceCode, node, node.name);
      return variable !== undefined && draftVars.has(variable);
    };
    const isDraftValue = (node) =>
      node.type === "MemberExpression" &&
      isDraftRef(node.object) &&
      staticPropertyName(node.property, node.computed) === "value";
    return {
      Program(node) {
        imports = importMap(node);
      },
      VariableDeclarator(node) {
        if (!node.init) return;
        const value = node.init;
        if (node.id.type === "Identifier" && isSettingsDraftCall(value)) {
          for (const v of context.sourceCode.getDeclaredVariables(node)) draftVars.add(v);
          return;
        }
        if (node.id.type === "Identifier" && isDraftValue(value)) {
          for (const v of context.sourceCode.getDeclaredVariables(node)) accessorVars.add(v);
          return;
        }
        if (node.id.type === "ObjectPattern" && (isDraftRef(value) || isSettingsDraftCall(value))) {
          const declared = context.sourceCode.getDeclaredVariables(node);
          for (const prop of node.id.properties) {
            if (prop.type !== "Property") continue;
            if (staticPropertyName(prop.key, prop.computed) !== "value") continue;
            const target = prop.value.type === "AssignmentPattern" ? prop.value.left : prop.value;
            if (target.type !== "Identifier") continue;
            const matched = declared.find((v) => v.name === target.name);
            if (matched) accessorVars.add(matched);
          }
        }
      },
      JSXOpeningElement(node) {
        if (node.name.type !== "JSXIdentifier" || !isSolidPrimitive(node.name.name, imports)) return;
        const keyed = jsxBooleanAttr(node, "keyed");
        if (keyed === undefined || keyed === false) return;
        keyedOpenings.push(node);
      },
      "Program:exit"() {
        for (const opening of keyedOpenings) {
          const when = jsxAttribute(opening, "when")?.value;
          const subject = when?.type === "JSXExpressionContainer" ? when.expression : undefined;
          if (subject?.type !== "CallExpression") continue;
          const callee = subject.callee;
          const isAccessorRef =
            callee.type === "Identifier" &&
            accessorVars.has(resolveVariable(context.sourceCode, callee, callee.name));
          if (isAccessorRef || isDraftValue(callee)) {
            context.report({ node: opening, messageId: "keyed" });
          }
        }
      },
    };
  },
};

const FIXTURE = `
  import { Show } from "solid-js";
  import { createSettingsDraft } from "../../settings/settings-draft.ts";
  const state = createSettingsDraft<{ id: string } | null>(null);
  const draft = state.value;
`;

export const cases = [
  { code: "<Show when={draft()} keyed>{() => <input />}</Show>;", errors: 1 },
  { code: "<Show when={state.value()} keyed>{() => <input />}</Show>;", errors: 1 },
  { code: `<Show when={state["value"]()} keyed>{() => <input />}</Show>;`, errors: 1 },
  { code: "function F() { const { value: aliased } = state; return <Show when={aliased()} keyed>{() => <input />}</Show>; }", errors: 1 },
  { code: "function F() { const { value: v } = createSettingsDraft<{ id: string } | null>(null); return <Show when={v()} keyed>{() => <input />}</Show>; }", errors: 1 },
  { code: "function F() { const { value } = createSettingsDraft<{ id: string } | null>(null); return <Show when={value()} keyed>{() => <input />}</Show>; }", errors: 1 },
  { code: "function F() { const { value: v } = createSettingsDraft<{ id: string } | null>(null); return <Show when={v()?.id} keyed>{() => <input />}</Show>; }", errors: 0 },
  { code: "function F() { const draft = () => ({ id: 'local' }); return <Show when={draft()} keyed>{() => <input />}</Show>; }", errors: 0 },
  { code: "<Show when={draft()?.id} keyed>{() => <input />}</Show>;", errors: 0 },
  { code: "<Show when={draft()}>{() => <input />}</Show>;", errors: 0 },
  { code: "<Show when={draft()} keyed={false}>{() => <input />}</Show>;", errors: 0 },
].map((entry) => ({ ...entry, file: "src/components/primitives/DenCheckbox.tsx", code: FIXTURE + entry.code }));
