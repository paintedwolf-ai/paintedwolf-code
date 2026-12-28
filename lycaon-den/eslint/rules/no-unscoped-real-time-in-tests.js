/**
 * Enforces lexically scoped fake-clock checks in JS/TS tests instead of a file-wide exemption.
 *
 * Reports fixed sleeps (`setTimeout` with non-zero delay outside loops, `waitForTimeout`,
 * `browser.pause`) and real-clock deadlines (`Date.now() + ...`, `performance.now() + ...`,
 * excluding `.toISOString(...)` timestamps) unless the required clock capability is
 * unconditionally active at that exact statement.
 *
 * Analysis limits:
 * - Intraprocedural per-file AST analysis: does not follow helper functions that install fake
 *   timers indirectly, dynamic `toFake` arrays, or cross-file setup modules.
 * - Conditional fake-timer installation (`if`, ternary, `try/catch`, logical short-circuit)
 *   does not count as an unconditional install for statements outside that branch.
 */

const SUITE_NAMES = new Set(["describe", "suite"]);
const TEST_NAMES = new Set(["it", "test"]);
const BEFORE_HOOKS = new Set(["beforeEach", "beforeAll"]);
const TIMER_FRAMEWORKS = new Set(["vi", "jest"]);
const LOOP_TYPES = new Set([
  "ForStatement",
  "ForInStatement",
  "ForOfStatement",
  "WhileStatement",
  "DoWhileStatement",
]);
const BRANCH_TYPES = new Set([
  "IfStatement",
  "ConditionalExpression",
  "SwitchCase",
  "CatchClause",
  "LogicalExpression",
]);
const FUNCTION_TYPES = new Set([
  "FunctionDeclaration",
  "FunctionExpression",
  "ArrowFunctionExpression",
]);

function emptyCaps() {
  return { timers: false, date: false, performance: false };
}

function cloneCaps(caps) {
  return { timers: caps.timers, date: caps.date, performance: caps.performance };
}

function mergeCaps(base, delta) {
  return {
    timers: base.timers || delta.timers,
    date: base.date || delta.date,
    performance: base.performance || delta.performance,
  };
}

function isLocalBinding(sourceCode, node, name) {
  let scope = sourceCode.getScope(node);
  while (scope && scope.type !== "global") {
    const variable = scope.set.get(name);
    if (variable && variable.defs.length > 0) {
      const isImported = variable.defs.every((d) => d.type === "ImportBinding");
      if (!isImported) return true;
    }
    scope = scope.upper;
  }
  return false;
}

function calleeName(callee) {
  if (!callee) return null;
  if (callee.type === "Identifier") return callee.name;
  if (
    callee.type === "MemberExpression" &&
    !callee.computed &&
    callee.object.type === "Identifier" &&
    callee.property.type === "Identifier"
  ) {
    // Handles describe.only / it.each / test.skip etc.
    if (
      SUITE_NAMES.has(callee.object.name) ||
      TEST_NAMES.has(callee.object.name)
    ) {
      return callee.object.name;
    }
  }
  if (callee.type === "CallExpression") {
    return calleeName(callee.callee);
  }
  return null;
}

function memberPath(node) {
  if (!node) return null;
  if (node.type === "Identifier") return [node.name];
  if (
    node.type === "MemberExpression" &&
    !node.computed &&
    node.property.type === "Identifier"
  ) {
    const left = memberPath(node.object);
    return left ? [...left, node.property.name] : null;
  }
  return null;
}

function isCallbackFn(node) {
  return Boolean(node && FUNCTION_TYPES.has(node.type));
}

function getCallbackArg(callNode) {
  for (let i = callNode.arguments.length - 1; i >= 0; i--) {
    if (isCallbackFn(callNode.arguments[i])) return callNode.arguments[i];
  }
  return null;
}

function parseToFakeCaps(arg) {
  if (!arg) return { timers: true, date: true, performance: true };
  if (arg.type !== "ObjectExpression") return emptyCaps();
  const toFakeProp = arg.properties.find(
    (p) =>
      p.type === "Property" &&
      !p.computed &&
      ((p.key.type === "Identifier" && p.key.name === "toFake") ||
        (p.key.type === "Literal" && p.key.value === "toFake")),
  );
  if (!toFakeProp) return { timers: true, date: true, performance: true };
  if (toFakeProp.value.type !== "ArrayExpression") return emptyCaps();
  const caps = emptyCaps();
  for (const el of toFakeProp.value.elements) {
    if (!el || el.type !== "Literal" || typeof el.value !== "string") {
      return emptyCaps();
    }
    if (el.value === "setTimeout") caps.timers = true;
    if (el.value === "Date") caps.date = true;
    if (el.value === "performance") caps.performance = true;
  }
  return caps;
}

function clockMutationForCall(sourceCode, callNode) {
  if (
    callNode.callee.type === "MemberExpression" &&
    callNode.callee.object.type === "CallExpression"
  ) {
    const chained = clockMutationForCall(sourceCode, callNode.callee.object);
    if (chained) return chained;
  }
  const path = memberPath(callNode.callee);
  if (!path || path.length < 2) return null;
  const root = path[0];
  if (isLocalBinding(sourceCode, callNode, root)) return null;

  if (TIMER_FRAMEWORKS.has(root) && path.length === 2) {
    const method = path[1];
    if (method === "useFakeTimers") {
      return { kind: "install", caps: parseToFakeCaps(callNode.arguments[0]) };
    }
    if (method === "setSystemTime") {
      return { kind: "install", caps: { timers: false, date: true, performance: false } };
    }
    if (method === "spyOn") {
      const target = callNode.arguments[0];
      if (target && target.type === "Identifier" && target.name === "Date" && !isLocalBinding(sourceCode, target, "Date")) {
        return { kind: "install", caps: { timers: false, date: true, performance: false } };
      }
    }
    if (method === "useRealTimers" || method === "restoreAllMocks") {
      return { kind: "restore" };
    }
  }
  if (path.length === 3 && path[1] === "clock" && path[2] === "install") {
    return { kind: "install", caps: { timers: true, date: true, performance: true } };
  }
  return null;
}

function isZeroLiteral(node) {
  return Boolean(node && node.type === "Literal" && node.value === 0);
}

function isPromiseExecutor(fnNode) {
  return Boolean(
    fnNode &&
      FUNCTION_TYPES.has(fnNode.type) &&
      fnNode.parent &&
      fnNode.parent.type === "NewExpression" &&
      fnNode.parent.callee.type === "Identifier" &&
      fnNode.parent.callee.name === "Promise",
  );
}

function isInsideLoopInSameFn(node) {
  let cur = node.parent;
  while (cur) {
    if (LOOP_TYPES.has(cur.type)) return true;
    if (FUNCTION_TYPES.has(cur.type) && !isPromiseExecutor(cur)) return false;
    cur = cur.parent;
  }
  return false;
}

function isClockPinExpression(node) {
  let cur = node.parent;
  while (cur && !FUNCTION_TYPES.has(cur.type) && cur.type !== "ExpressionStatement" && cur.type !== "VariableDeclarator") {
    if (
      cur.type === "CallExpression" &&
      cur.callee.type === "MemberExpression" &&
      !cur.callee.computed &&
      cur.callee.property.type === "Identifier"
    ) {
      const prop = cur.callee.property.name;
      if (prop === "toISOString" || prop === "setSystemTime" || prop === "mockReturnValue" || prop === "mockReturnValueOnce") {
        return true;
      }
    }
    cur = cur.parent;
  }
  return false;
}

function unwrapStatementCall(stmt) {
  if (!stmt) return null;
  if (stmt.type === "ExpressionStatement") {
    const expr = stmt.expression.type === "AwaitExpression" ? stmt.expression.argument : stmt.expression;
    return expr.type === "CallExpression" ? expr : null;
  }
  return null;
}

function computeHookEffect(sourceCode, fnNode, incomingCaps) {
  let caps = cloneCaps(incomingCaps);
  const body = fnNode.body;
  if (!body) return caps;
  if (body.type !== "BlockStatement") {
    const expr = body.type === "AwaitExpression" ? body.argument : body;
    if (expr.type === "CallExpression") {
      const mut = clockMutationForCall(sourceCode, expr);
      if (mut?.kind === "install") caps = mergeCaps(caps, mut.caps);
      else if (mut?.kind === "restore") caps = emptyCaps();
    }
    return caps;
  }
  for (const stmt of body.body) {
    const call = unwrapStatementCall(stmt);
    if (!call) continue;
    const mut = clockMutationForCall(sourceCode, call);
    if (mut?.kind === "install") caps = mergeCaps(caps, mut.caps);
    else if (mut?.kind === "restore") caps = emptyCaps();
  }
  return caps;
}

function walkNode(node, visitor) {
  if (!node || typeof node !== "object") return;
  if (visitor(node) === false) return;
  for (const key of Object.keys(node)) {
    if (key === "parent" || key === "range" || key === "loc") continue;
    const child = node[key];
    if (Array.isArray(child)) {
      for (const item of child) {
        if (item && typeof item.type === "string") walkNode(item, visitor);
      }
    } else if (child && typeof child.type === "string") {
      walkNode(child, visitor);
    }
  }
}

export default {
  meta: {
    type: "problem",
    docs: {
      description:
        "Require lexically active fake-clock setup for fixed sleeps and real-clock deadlines in tests",
    },
    schema: [],
    messages: {
      fixedSleep:
        "Fixed sleep without an active fake timer in this scope: wait on the event or install fake timers in this test or its enclosing beforeEach/beforeAll.",
      realDeadline:
        "Deadline on the real clock without fake {{clock}} active in this scope: pin or inject the clock, or install fake {{clock}} in this test or its enclosing setup.",
    },
  },
  create(context) {
    const sourceCode = context.sourceCode;

    function checkSubtree(node, caps) {
      walkNode(node, (cur) => {
        if (cur.type === "CallExpression") {
          const path = memberPath(cur.callee);
          if (path) {
            // setTimeout(fn, delay > 0) outside loops
            if (
              path.length === 1 &&
              path[0] === "setTimeout" &&
              !isLocalBinding(sourceCode, cur, "setTimeout") &&
              cur.arguments.length >= 2 &&
              !isZeroLiteral(cur.arguments[1]) &&
              !isInsideLoopInSameFn(cur) &&
              !caps.timers
            ) {
              context.report({ node: cur, messageId: "fixedSleep" });
            } else if (
              path.length >= 2 &&
              path[path.length - 1] === "waitForTimeout" &&
              !isLocalBinding(sourceCode, cur, path[0]) &&
              !caps.timers
            ) {
              context.report({ node: cur, messageId: "fixedSleep" });
            } else if (
              path.length === 2 &&
              path[0] === "browser" &&
              path[1] === "pause" &&
              !isLocalBinding(sourceCode, cur, "browser") &&
              !caps.timers
            ) {
              context.report({ node: cur, messageId: "fixedSleep" });
            }
          }
        }
        if (cur.type === "BinaryExpression" && cur.operator === "+") {
          const left = cur.left;
          if (left.type === "CallExpression") {
            const path = memberPath(left.callee);
            if (
              path &&
              path.length === 2 &&
              path[1] === "now" &&
              (path[0] === "Date" || path[0] === "performance") &&
              !isLocalBinding(sourceCode, left, path[0]) &&
              !isClockPinExpression(cur)
            ) {
              const covered = path[0] === "Date" ? caps.date : caps.performance;
              if (!covered) {
                context.report({
                  node: cur,
                  messageId: "realDeadline",
                  data: { clock: path[0] },
                });
              }
            }
          }
        }
      });
    }

    function analyzeStatements(statements, inheritedCaps, inSuite) {
      let suiteCaps = cloneCaps(inheritedCaps);
      let linearCaps = cloneCaps(inheritedCaps);

      for (const stmt of statements) {
        const call = unwrapStatementCall(stmt);
        const name = call ? calleeName(call.callee) : null;

        // Suite block: describe(...)
        if (inSuite && call && name && SUITE_NAMES.has(name)) {
          const cb = getCallbackArg(call);
          if (cb && cb.body.type === "BlockStatement") {
            analyzeStatements(cb.body.body, suiteCaps, true);
            continue;
          }
        }

        // Hook block: beforeEach(...) / beforeAll(...)
        if (inSuite && call && name && BEFORE_HOOKS.has(name)) {
          const cb = getCallbackArg(call);
          if (cb) {
            if (cb.body.type === "BlockStatement") {
              analyzeStatements(cb.body.body, suiteCaps, false);
            } else {
              checkSubtree(cb.body, suiteCaps);
            }
            suiteCaps = computeHookEffect(sourceCode, cb, suiteCaps);
            continue;
          }
        }

        // Test block: it(...) / test(...)
        if (inSuite && call && name && TEST_NAMES.has(name)) {
          const cb = getCallbackArg(call);
          if (cb) {
            if (cb.body.type === "BlockStatement") {
              analyzeStatements(cb.body.body, suiteCaps, false);
            } else {
              checkSubtree(cb.body, suiteCaps);
            }
            continue;
          }
        }

        // Sequential statements inside a test/hook body.
        const activeCaps = inSuite ? suiteCaps : linearCaps;
        if (!inSuite && call) {
          const mut = clockMutationForCall(sourceCode, call);
          if (mut?.kind === "install") {
            linearCaps = mergeCaps(linearCaps, mut.caps);
            continue;
          }
          if (mut?.kind === "restore") {
            linearCaps = emptyCaps();
            continue;
          }
        }

        // Conditional branches do not leak fake-timer installation to subsequent statements.
        if (BRANCH_TYPES.has(stmt.type)) {
          checkSubtree(stmt, activeCaps);
          continue;
        }

        checkSubtree(stmt, activeCaps);
      }
    }

    return {
      Program(node) {
        analyzeStatements(node.body, emptyCaps(), true);
      },
    };
  },
};

export const cases = [
  // 1. Sibling test false pass: fake timers in test A do not exempt test B.
  {
    file: "src/test/test-infrastructure-contract.test.ts",
    code: `
      import { it, vi } from "vitest";
      it("uses fake timers", () => {
        vi.useFakeTimers();
        setTimeout(() => {}, 50);
      });
      it("sibling sleeps on real clock", () => {
        setTimeout(() => {}, 50);
      });
    `,
    errors: 1,
  },
  // 2. Before timer install: sleep before vi.useFakeTimers() is flagged.
  {
    file: "src/test/test-infrastructure-contract.test.ts",
    code: `
      import { it, vi } from "vitest";
      it("sleeps before install", () => {
        setTimeout(() => {}, 50);
        vi.useFakeTimers();
      });
    `,
    errors: 1,
  },
  // 3. After restore: sleep after vi.useRealTimers() is flagged.
  {
    file: "src/test/test-infrastructure-contract.test.ts",
    code: `
      import { it, vi } from "vitest";
      it("sleeps after restore", () => {
        vi.useFakeTimers();
        setTimeout(() => {}, 50);
        vi.useRealTimers();
        setTimeout(() => {}, 50);
      });
    `,
    errors: 1,
  },
  // 4. Date-only spy does not exempt setTimeout or performance.now() deadline.
  {
    file: "src/test/test-infrastructure-contract.test.ts",
    code: `
      import { it, vi } from "vitest";
      it("date-only spy", () => {
        vi.spyOn(Date, "now").mockReturnValue(1000);
        const okDeadline = Date.now() + 500;
        const badPerf = performance.now() + 500;
        setTimeout(() => {}, 50);
        void okDeadline;
        void badPerf;
      });
    `,
    errors: 2,
  },
  // 5. Partial fake timer sets only exempt the faked capabilities.
  {
    file: "src/test/test-infrastructure-contract.test.ts",
    code: `
      import { it, vi } from "vitest";
      it("partial Date only", () => {
        vi.useFakeTimers({ toFake: ["Date"] });
        const ok = Date.now() + 100;
        setTimeout(() => {}, 50);
        void ok;
      });
      it("partial setTimeout only", () => {
        vi.useFakeTimers({ toFake: ["setTimeout"] });
        setTimeout(() => {}, 50);
        const bad = Date.now() + 100;
        void bad;
      });
    `,
    errors: 2,
  },
  // 6. Conditional setup does not exempt subsequent statements.
  {
    file: "src/test/test-infrastructure-contract.test.ts",
    code: `
      import { it, vi } from "vitest";
      it("conditional install", () => {
        if (Math.random() > 0.5) {
          vi.useFakeTimers();
        }
        setTimeout(() => {}, 50);
      });
    `,
    errors: 1,
  },
  // 7. Nested hook ordering: inner restore overrides outer beforeEach install; positive suite control passes.
  {
    file: "src/test/test-infrastructure-contract.test.ts",
    code: `
      import { beforeEach, describe, it, vi } from "vitest";
      describe("outer", () => {
        beforeEach(() => {
          vi.useFakeTimers();
        });
        it("positive suite control", () => {
          setTimeout(() => {}, 50);
        });
        describe("inner restored", () => {
          beforeEach(() => {
            vi.useRealTimers();
          });
          it("sleeps after inner restore", () => {
            setTimeout(() => {}, 50);
          });
        });
      });
    `,
    errors: 1,
  },
  // 8. Unrelated local names: shadowed vi does not exempt; shadowed setTimeout does not false-positive.
  {
    file: "src/test/test-infrastructure-contract.test.ts",
    code: `
      import { it } from "vitest";
      it("shadowed vi", () => {
        const vi = { useFakeTimers() {} };
        vi.useFakeTimers();
        setTimeout(() => {}, 50);
      });
      it("shadowed setTimeout", () => {
        const setTimeout = (_fn: () => void, _ms: number) => 0;
        setTimeout(() => {}, 50);
      });
    `,
    errors: 1,
  },
];
