/**
 * Enforces lexically scoped fake-clock checks in JS/TS tests instead of a file-wide exemption.
 *
 * Reports fixed sleeps (`setTimeout`/`window.setTimeout`/`globalThis.setTimeout` with non-zero
 * delay outside loops, numeric `sleep`/`delay`/`wait` outside loops, `*.waitForTimeout`,
 * `browser.pause`) and real-clock deadlines (`Date.now() + ...`, `performance.now() + ...`,
 * excluding `.toISOString(...)` timestamps and clock-pinning expressions) unless the required
 * clock capability is unconditionally active at that exact statement.
 *
 * Analysis limits:
 * - Intraprocedural per-file AST analysis: does not follow helper functions that install fake
 *   timers indirectly, dynamic `toFake` arrays, option spreads, or cross-file setup modules.
 * - Conditional fake-timer installation does not carry out of its branch; conditional restore
 *   conservatively clears active fake-clock capabilities after its branch.
 * - `page.clock.install()` only fakes the browser page clock, not the test runner's clock or
 *   `waitForTimeout`, so it never exempts runner sleeps or deadlines.
 */

const SUITE_NAMES = new Set(["describe", "suite"]);
const TEST_NAMES = new Set(["it", "test"]);
const BEFORE_HOOKS = new Set(["beforeEach", "beforeAll"]);
const TIMER_FRAMEWORK_SOURCES = {
  vi: new Set(["vitest"]),
  jest: new Set(["@jest/globals"]),
};
const SPY_IMPL_METHODS = new Set([
  "mockReturnValue",
  "mockReturnValueOnce",
  "mockImplementation",
  "mockImplementationOnce",
]);
const NUMERIC_SLEEP_NAMES = new Set(["sleep", "delay", "wait"]);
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
  "SwitchStatement",
  "TryStatement",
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

function findVariable(sourceCode, node, name) {
  let scope = sourceCode.getScope(node);
  while (scope && scope.type !== "global") {
    const variable = scope.set.get(name);
    if (variable && variable.defs.length > 0) return variable;
    scope = scope.upper;
  }
  return null;
}

function isLocalBinding(sourceCode, node, name) {
  const variable = findVariable(sourceCode, node, name);
  if (!variable) return false;
  return !variable.defs.every((d) => d.type === "ImportBinding");
}

function isTimerFramework(sourceCode, node, name) {
  const allowedSources = TIMER_FRAMEWORK_SOURCES[name];
  if (!allowedSources) return false;
  const variable = findVariable(sourceCode, node, name);
  if (!variable) return true; // Ambient global `vi` / `jest`.
  return variable.defs.every(
    (d) =>
      d.type === "ImportBinding" &&
      d.parent?.type === "ImportDeclaration" &&
      allowedSources.has(d.parent.source?.value),
  );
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
    if (SUITE_NAMES.has(callee.object.name) || TEST_NAMES.has(callee.object.name)) {
      return callee.object.name;
    }
  }
  if (callee.type === "CallExpression") return calleeName(callee.callee);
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

function getCallbackArg(callNode) {
  for (let i = callNode.arguments.length - 1; i >= 0; i--) {
    if (FUNCTION_TYPES.has(callNode.arguments[i]?.type)) return callNode.arguments[i];
  }
  return null;
}

function parseToFakeCaps(arg) {
  if (!arg) return { timers: true, date: true, performance: true };
  if (arg.type !== "ObjectExpression") return emptyCaps();
  if (arg.properties.some((p) => p.type !== "Property")) return emptyCaps();
  const toFakeProp = arg.properties.find(
    (p) =>
      !p.computed &&
      ((p.key.type === "Identifier" && p.key.name === "toFake") ||
        (p.key.type === "Literal" && p.key.value === "toFake")),
  );
  if (!toFakeProp) return { timers: true, date: true, performance: true };
  if (toFakeProp.value.type !== "ArrayExpression") return emptyCaps();
  const caps = emptyCaps();
  for (const el of toFakeProp.value.elements) {
    if (!el || el.type !== "Literal" || typeof el.value !== "string") return emptyCaps();
    if (el.value === "setTimeout") caps.timers = true;
    if (el.value === "Date") caps.date = true;
    if (el.value === "performance") caps.performance = true;
  }
  return caps;
}

function isDateNowSpyWithFakeImpl(sourceCode, callNode) {
  let hasFakeImpl = false;
  let cur = callNode;
  while (
    cur &&
    cur.type === "CallExpression" &&
    cur.callee.type === "MemberExpression" &&
    !cur.callee.computed &&
    cur.callee.property.type === "Identifier" &&
    cur.callee.object.type === "CallExpression"
  ) {
    if (SPY_IMPL_METHODS.has(cur.callee.property.name)) hasFakeImpl = true;
    cur = cur.callee.object;
  }
  if (!hasFakeImpl || !cur || cur.type !== "CallExpression") return false;
  const path = memberPath(cur.callee);
  if (!path || path.length !== 2 || path[1] !== "spyOn") return false;
  if (!isTimerFramework(sourceCode, cur, path[0])) return false;
  const target = cur.arguments[0];
  const method = cur.arguments[1];
  return Boolean(
    target &&
      target.type === "Identifier" &&
      target.name === "Date" &&
      !isLocalBinding(sourceCode, target, "Date") &&
      method &&
      method.type === "Literal" &&
      method.value === "now",
  );
}

function clockMutationForCall(sourceCode, callNode) {
  if (isDateNowSpyWithFakeImpl(sourceCode, callNode)) {
    return { kind: "install", caps: { timers: false, date: true, performance: false } };
  }
  const path = memberPath(callNode.callee);
  if (!path || path.length !== 2) return null;
  if (!isTimerFramework(sourceCode, callNode, path[0])) return null;
  const method = path[1];
  if (method === "useFakeTimers") {
    return { kind: "install", caps: parseToFakeCaps(callNode.arguments[0]) };
  }
  if (method === "setSystemTime") {
    return { kind: "install", caps: { timers: false, date: true, performance: false } };
  }
  if (method === "useRealTimers" || method === "restoreAllMocks") {
    return { kind: "restore" };
  }
  return null;
}

function isZeroLiteral(node) {
  return Boolean(node && node.type === "Literal" && node.value === 0);
}

function isPositiveNumberLiteral(node) {
  return Boolean(node && node.type === "Literal" && typeof node.value === "number" && node.value > 0);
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
  while (
    cur &&
    !FUNCTION_TYPES.has(cur.type) &&
    cur.type !== "ExpressionStatement" &&
    cur.type !== "VariableDeclarator"
  ) {
    if (
      cur.type === "CallExpression" &&
      cur.callee.type === "MemberExpression" &&
      !cur.callee.computed &&
      cur.callee.property.type === "Identifier"
    ) {
      const prop = cur.callee.property.name;
      if (
        prop === "toISOString" ||
        prop === "setSystemTime" ||
        prop === "mockReturnValue" ||
        prop === "mockReturnValueOnce"
      ) {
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
    const expr =
      stmt.expression.type === "AwaitExpression"
        ? stmt.expression.argument
        : stmt.expression;
    return expr.type === "CallExpression" ? expr : null;
  }
  if (stmt.type === "VariableDeclaration" && stmt.declarations.length === 1) {
    const init = stmt.declarations[0]?.init;
    const expr = init?.type === "AwaitExpression" ? init.argument : init;
    return expr?.type === "CallExpression" ? expr : null;
  }
  return null;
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

function subtreeContainsRestore(sourceCode, node) {
  let found = false;
  walkNode(node, (cur) => {
    if (found) return false;
    if (FUNCTION_TYPES.has(cur.type)) return false;
    if (cur.type === "CallExpression" && clockMutationForCall(sourceCode, cur)?.kind === "restore") {
      found = true;
      return false;
    }
  });
  return found;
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
            const isSetTimeout =
              (path.length === 1 &&
                path[0] === "setTimeout" &&
                !isLocalBinding(sourceCode, cur, "setTimeout")) ||
              (path.length === 2 &&
                (path[0] === "window" || path[0] === "globalThis") &&
                path[1] === "setTimeout" &&
                !isLocalBinding(sourceCode, cur, path[0]));
            if (
              isSetTimeout &&
              cur.arguments.length >= 2 &&
              !isZeroLiteral(cur.arguments[1]) &&
              !isInsideLoopInSameFn(cur) &&
              !caps.timers
            ) {
              context.report({ node: cur, messageId: "fixedSleep" });
            } else if (
              NUMERIC_SLEEP_NAMES.has(path[path.length - 1]) &&
              cur.arguments.length >= 1 &&
              isPositiveNumberLiteral(cur.arguments[0]) &&
              !isInsideLoopInSameFn(cur) &&
              !caps.timers
            ) {
              context.report({ node: cur, messageId: "fixedSleep" });
            } else if (
              path.length >= 2 &&
              path[path.length - 1] === "waitForTimeout"
            ) {
              context.report({ node: cur, messageId: "fixedSleep" });
            } else if (
              path.length >= 2 &&
              path[path.length - 2] === "browser" &&
              path[path.length - 1] === "pause"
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

    function analyzeLinear(bodyNode, incomingCaps) {
      let caps = cloneCaps(incomingCaps);
      const statements =
        bodyNode.type === "BlockStatement"
          ? bodyNode.body
          : [{ type: "ExpressionStatement", expression: bodyNode }];
      for (const stmt of statements) {
        const call = unwrapStatementCall(stmt);
        if (call) {
          const mut = clockMutationForCall(sourceCode, call);
          if (mut?.kind === "install") {
            checkSubtree(stmt, caps);
            caps = mergeCaps(caps, mut.caps);
            continue;
          }
          if (mut?.kind === "restore") {
            caps = emptyCaps();
            continue;
          }
        }
        checkSubtree(stmt, caps);
        if (BRANCH_TYPES.has(stmt.type) && subtreeContainsRestore(sourceCode, stmt)) {
          caps = emptyCaps();
        }
      }
      return caps;
    }

    function analyzeSuite(statements, inheritedTestCaps) {
      let testCaps = cloneCaps(inheritedTestCaps);
      const topLevelCaps = emptyCaps();

      for (const stmt of statements) {
        const call = unwrapStatementCall(stmt);
        const name = call ? calleeName(call.callee) : null;

        if (call && name && SUITE_NAMES.has(name)) {
          const cb = getCallbackArg(call);
          if (cb && cb.body.type === "BlockStatement") {
            analyzeSuite(cb.body.body, testCaps);
            continue;
          }
        }

        if (call && name && BEFORE_HOOKS.has(name)) {
          const cb = getCallbackArg(call);
          if (cb) {
            testCaps = analyzeLinear(cb.body, testCaps);
            continue;
          }
        }

        if (call && name && TEST_NAMES.has(name)) {
          const cb = getCallbackArg(call);
          if (cb) {
            analyzeLinear(cb.body, testCaps);
            continue;
          }
        }

        // Top-level suite statements are never exempted by beforeEach/beforeAll hooks.
        checkSubtree(stmt, topLevelCaps);
      }
    }

    return {
      Program(node) {
        analyzeSuite(node.body, emptyCaps());
      },
    };
  },
};

const CANARY_TEST_FILE = "src/test/test-infrastructure-contract.test.ts";

export const cases = [
  // 1. Sibling test isolation.
  {
    file: CANARY_TEST_FILE,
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
  // 2. Before timer install and after restore.
  {
    file: CANARY_TEST_FILE,
    code: `
      import { it, vi } from "vitest";
      it("before install and after restore", () => {
        setTimeout(() => {}, 50);
        vi.useFakeTimers();
        setTimeout(() => {}, 50);
        vi.useRealTimers();
        setTimeout(() => {}, 50);
      });
    `,
    errors: 2,
  },
  // 3. Date-only spy: only vi.spyOn(Date, "now") with fake impl exempts Date.now(); bare spy and other methods do not.
  {
    file: CANARY_TEST_FILE,
    code: `
      import { it, vi } from "vitest";
      it("date-only spy with impl", () => {
        vi.spyOn(Date, "now").mockReturnValue(1000);
        const okDeadline = Date.now() + 500;
        const badPerf = performance.now() + 500;
        setTimeout(() => {}, 50);
        void okDeadline;
        void badPerf;
      });
      it("bare spy and other method", () => {
        vi.spyOn(Date, "now");
        vi.spyOn(Date, "UTC").mockReturnValue(0);
        const badDate = Date.now() + 500;
        void badDate;
      });
    `,
    errors: 3,
  },
  // 4. Partial toFake sets and option spreads.
  {
    file: CANARY_TEST_FILE,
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
      it("option spread not trusted", () => {
        const opts = {};
        vi.useFakeTimers({ ...opts });
        setTimeout(() => {}, 50);
      });
    `,
    errors: 3,
  },
  // 5. Conditional install does not exempt; conditional restore clears active fake timers.
  {
    file: CANARY_TEST_FILE,
    code: `
      import { it, vi } from "vitest";
      it("conditional install", () => {
        if (Math.random() > 0.5) {
          vi.useFakeTimers();
        }
        setTimeout(() => {}, 50);
      });
      it("conditional restore", () => {
        vi.useFakeTimers();
        if (Math.random() > 0.5) {
          vi.useRealTimers();
        }
        setTimeout(() => {}, 50);
      });
    `,
    errors: 2,
  },
  // 6. Nested hook ordering, positive suite control, and beforeEach not exempting describe body.
  {
    file: CANARY_TEST_FILE,
    code: `
      import { beforeEach, describe, it, vi } from "vitest";
      describe("outer", () => {
        beforeEach(() => {
          vi.useFakeTimers();
        });
        setTimeout(() => {}, 50);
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
    errors: 2,
  },
  // 7. Playwright waitForTimeout and browser.pause are external to runner timers even under vi.useFakeTimers().
  {
    file: "e2e/sidecar-cors.spec.ts",
    code: `
      import { test } from "@playwright/test";
      declare const vi: { useFakeTimers(): void };
      test("playwright external waits", async ({ page }) => {
        await page.clock.install();
        vi.useFakeTimers();
        await page.waitForTimeout(100);
        const browser = { pause: (_ms: number) => Promise.resolve() };
        await browser.pause(50);
      });
    `,
    errors: 2,
  },
  // 8. Restored TS_SLEEPS coverage (window.setTimeout, numeric sleep/utils.delay) & non-vitest vi import / local shadows.
  {
    file: CANARY_TEST_FILE,
    code: `
      import { it } from "vitest";
      import { vi } from "./not-vitest.ts";
      declare function sleep(ms: number): Promise<void>;
      declare const utils: { delay(ms: number): Promise<void> };
      it("non-vitest vi and restored sleep forms", async () => {
        vi.useFakeTimers();
        window.setTimeout(() => {}, 50);
        await sleep(50);
        await utils.delay(50);
      });
      it("shadowed setTimeout", () => {
        const setTimeout = (_fn: () => void, _ms: number) => 0;
        setTimeout(() => {}, 50);
      });
    `,
    errors: 3,
  },
];
