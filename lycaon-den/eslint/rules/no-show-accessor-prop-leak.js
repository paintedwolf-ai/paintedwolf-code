import {
  importBindingMap,
  importMap,
  isFunctionExpression,
  isSolidPrimitive,
  jsxBooleanAttr,
  resolveVariable,
  walk,
} from "./ast.js";

export default {
  meta: {
    type: "problem",
    docs: { description: "A non-keyed Show accessor is not called inside a component prop." },
    schema: [],
    messages: {
      leak: "This prop outlives the Show branch and reads its accessor after the value is gone. Add `keyed`, or use ShowLatest when a remount would discard what the user is editing.",
    },
  },
  create(context) {
    const keys = context.sourceCode.visitorKeys;
    let imports = new Map();
    let bindings = new Map();
    const callsAccessor = (node, accessorVar, accessorName) =>
      walk(node, keys, (inner) => {
        if (inner.type !== "CallExpression" || inner.callee.type !== "Identifier" || inner.callee.name !== accessorName) {
          return false;
        }
        if (!accessorVar) return true;
        return resolveVariable(context.sourceCode, inner.callee, accessorName) === accessorVar;
      });
    const isSolidShow = (opening) => {
      if (opening.name.type !== "JSXIdentifier") return false;
      const localName = opening.name.name;
      const binding = bindings.get(localName);
      if (!binding || binding.source !== "solid-js" || binding.imported !== "Show") return false;
      const resolved = resolveVariable(context.sourceCode, opening, localName);
      if (resolved && resolved.defs.length > 0 && resolved.defs.every((def) => def.type !== "ImportBinding")) {
        return false;
      }
      return true;
    };
    return {
      Program(node) {
        imports = importMap(node);
        bindings = importBindingMap(node);
      },
      JSXElement(node) {
        const opening = node.openingElement;
        if (!isSolidShow(opening)) return;
        const keyed = jsxBooleanAttr(opening, "keyed");
        if (keyed !== undefined && keyed !== false) return;
        for (const child of node.children) {
          if (child.type !== "JSXExpressionContainer" || !isFunctionExpression(child.expression)) continue;
          const [accessor] = child.expression.params;
          if (accessor?.type !== "Identifier") continue;
          const accessorVar = context.sourceCode.getDeclaredVariables(child.expression).find((v) => v.name === accessor.name);
          walk(child.expression.body, keys, (inner) => {
            if (inner.type !== "JSXOpeningElement" || inner.name.type !== "JSXIdentifier") return;
            if (!/^[A-Z]/.test(inner.name.name) || isSolidPrimitive(inner.name.name, imports)) return;
            for (const attribute of inner.attributes) {
              if (attribute.type !== "JSXAttribute" || attribute.value?.type !== "JSXExpressionContainer") continue;
              if (callsAccessor(attribute.value.expression, accessorVar, accessor.name)) {
                context.report({ node: attribute.value, messageId: "leak" });
              }
            }
          });
        }
      },
    };
  },
};

const FIXTURE = `
  import { Show, Show as Branch } from "solid-js";
  declare const subject: () => { id: string } | undefined;
  declare function Card(props: { id: string }): null;
`;

export const cases = [
  { code: "<Show when={subject()}>{(value) => <Card id={value().id} />}</Show>;", errors: 1 },
  { code: "<Show when={subject()} keyed={false}>{(value) => <Card id={value().id} />}</Show>;", errors: 1 },
  { code: "<Branch when={subject()}>{(value) => <Card id={value().id} />}</Branch>;", errors: 1 },
  { code: "<Show when={subject()} keyed>{(value) => <Card id={value.id} />}</Show>;", errors: 0 },
  { code: "<Show when={subject()} keyed={true}>{(value) => <Card id={value.id} />}</Show>;", errors: 0 },
  { code: "<Show when={subject()}>{(value) => <span title={value().id} />}</Show>;", errors: 0 },
  {
    code: `function Local() { function Show(_p: { when: unknown; children: (v: () => { id: string }) => unknown }) { return null; } return <Show when={subject()}>{(value) => <Card id={value().id} />}</Show>; }`,
    errors: 0,
  },
].map((entry) => ({ ...entry, file: "src/components/primitives/DenCheckbox.tsx", code: FIXTURE + entry.code }));
