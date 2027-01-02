// Proves the lint invariants can fail: every invariant and local rule is run through the
// shipped config on source seeded with its violation.
import { globSync, mkdirSync, mkdtempSync, rmSync, writeFileSync } from "node:fs";
import os from "node:os";
import path from "node:path";
import { ESLint } from "eslint";
import plugin from "./plugin.js";
import invariants from "./invariants/index.js";
import { loadDeclaredProviderKinds } from "./invariants/provider-boundary.js";
import { cases as computationCases } from "./rules/no-computation-in-jsx-callback.js";
import { cases as errorTextCases } from "./rules/no-error-text-branching.js";
import { cases as statusCases } from "./rules/no-http-error-status-branching.js";
import { cases as draftCases } from "./rules/no-keyed-settings-draft.js";
import { cases as scrollCases } from "./rules/no-native-smooth-scroll.js";
import { cases as navigatorPlatformCases } from "./rules/no-navigator-platform-sniffing.js";
import { cases as leakCases } from "./rules/no-show-accessor-prop-leak.js";
import { cases as groupCases } from "./rules/no-redeclared-vocab-groups.js";
import { cases as vocabLiteralCases } from "./rules/no-vocab-literal-comparisons.js";
import { cases as vocabExhaustiveCases } from "./rules/require-exhaustive-vocab-defaults.js";
import { cases as clockScopeCases } from "./rules/no-unscoped-real-time-in-tests.js";

const denRoot = path.resolve(import.meta.dirname, "..");
const failures = [];

// An invariant that governs nothing, or exempts nothing, has outlived its subject.
const names = new Set();
for (const invariant of invariants) {
  if (names.has(invariant.name)) failures.push(`${invariant.name}: declared twice`);
  names.add(invariant.name);
  for (const glob of [...invariant.files, ...(invariant.ignores ?? [])]) {
    if (globSync(glob, { cwd: denRoot }).length === 0) failures.push(`${invariant.name}: ${glob} matches no file`);
  }
}

function countRuleErrors(result, entry) {
  return result.messages.filter(
    (message) =>
      message.severity === 2 &&
      message.ruleId === entry.rule &&
      (!entry.marker || message.message.includes(entry.marker)),
  ).length;
}

const ruleCaseMap = new Map([
  ["no-computation-in-jsx-callback", computationCases],
  ["no-error-text-branching", errorTextCases],
  ["no-http-error-status-branching", statusCases],
  ["no-keyed-settings-draft", draftCases],
  ["no-native-smooth-scroll", scrollCases],
  ["no-navigator-platform-sniffing", navigatorPlatformCases],
  ["no-show-accessor-prop-leak", leakCases],
  ["no-redeclared-vocab-groups", groupCases],
  ["no-vocab-literal-comparisons", vocabLiteralCases],
  ["require-exhaustive-vocab-defaults", vocabExhaustiveCases],
  ["no-unscoped-real-time-in-tests", clockScopeCases],
]);

// Every rule registered on the plugin must have live seeded cases derived from plugin.rules.
const registeredLocalRules = Object.keys(plugin.rules).filter((name) => name !== "invariants");
for (const ruleName of registeredLocalRules) {
  const entries = ruleCaseMap.get(ruleName);
  if (!entries || entries.length === 0) {
    failures.push(`den/${ruleName}: registered in plugin.js without seeded canary cases`);
  }
}
for (const ruleName of ruleCaseMap.keys()) {
  if (!Object.hasOwn(plugin.rules, ruleName)) {
    failures.push(`den/${ruleName}: seeded in canary.js but not registered in plugin.js`);
  }
}

const cases = [
  ...invariants.flatMap((invariant) => [
    {
      label: invariant.name,
      rule: "den/invariants",
      file: invariant.seed.file ?? invariant.files[0],
      code: invariant.seed.code,
      marker: `[${invariant.name}]`,
      some: true,
    },
    ...(invariant.cases ?? []).map((extra) => ({
      ...extra,
      label: invariant.name,
      rule: "den/invariants",
      file: extra.file ?? invariant.seed.file ?? invariant.files[0],
      marker: `[${invariant.name}]`,
    })),
  ]),
  ...registeredLocalRules.flatMap((ruleName) => {
    const rule = `den/${ruleName}`;
    return (ruleCaseMap.get(ruleName) ?? []).map((entry) => ({ ...entry, label: rule, rule }));
  }),
  ...[
    { code: `export const Seed = () => <div class="flex flex-col flex-row" />;`, some: true },
    { code: `import { cn } from "../../shared/cn.ts"; export const Seed = () => <div class={cn("flex flex-col flex-row")} />;`, some: true },
    { code: `import { cn } from "../../shared/cn.ts"; export const Seed = () => <div class={cn("flex flex-col gap-2", "rounded-den")} />;`, errors: 0 },
  ].map((entry) => ({
    ...entry,
    label: "tailwindcss/no-contradicting-classname",
    rule: "tailwindcss/no-contradicting-classname",
    file: "src/components/tool/ToolPartCard.tsx",
  })),
];

const eslint = new ESLint({ cwd: denRoot });
for (const entry of cases) {
  const [result] = await eslint.lintText(entry.code, { filePath: path.join(denRoot, entry.file) });
  const fatals = result.messages.filter((message) => message.fatal);
  if (fatals.length > 0) {
    failures.push(`${entry.label}: fatal parse error in ${entry.file}: ${fatals[0].message}\n    ${entry.code.trim()}`);
    continue;
  }
  const ignored = result.messages.find((message) => message.ruleId === null && /ignored/i.test(message.message));
  if (ignored) {
    failures.push(`${entry.label}: input file was ignored (${entry.file}): ${ignored.message}`);
    continue;
  }
  const found = countRuleErrors(result, entry);
  // A seed may trip its rule more than once; a rule case states its exact count.
  if (entry.some ? found === 0 : found !== entry.errors) {
    failures.push(`${entry.label}: expected ${entry.some ? "an error report" : `${entry.errors} error report(s)`} in ${entry.file}, found ${found}\n    ${entry.code.trim()}`);
  }
}

// Verify configured ESLint routing covers every test-code.json path class under Den roots.
const clockScopeRouteChecks = [
  { file: "shared/__tests__/clock.ts", active: true },
  { file: "shared/clock.spec.integration.ts", active: true },
  { file: "src/clock.test.browser.ts", active: true },
  { file: "src/test_clock.ts", active: true },
  { file: "src/testcorpus/clock.ts", active: true },
  { file: "src/verification_tests/clock.ts", active: true },
  { file: "e2e/sidecar-cors.spec.ts", active: true },
  { file: "src/App.tsx", active: false },
];
for (const route of clockScopeRouteChecks) {
  const cfg = await eslint.calculateConfigForFile(path.join(denRoot, route.file));
  const setting = cfg?.rules?.["den/no-unscoped-real-time-in-tests"];
  const active = Array.isArray(setting) ? setting[0] !== 0 && setting[0] !== "off" : Boolean(setting && setting !== "off");
  if (active !== route.active) {
    failures.push(`den/no-unscoped-real-time-in-tests routing: expected active=${route.active} for ${route.file}, got ${active}`);
  }
}

// Prove that demoting a rule to warning severity fails error-only canary enforcement.
const demotedEslint = new ESLint({
  cwd: denRoot,
  overrideConfig: [{ rules: { "den/invariants": ["warn", invariants] } }],
});
const demotionSample = cases.find((entry) => entry.rule === "den/invariants" && entry.some);
if (demotionSample) {
  const [demotedResult] = await demotedEslint.lintText(demotionSample.code, {
    filePath: path.join(denRoot, demotionSample.file),
  });
  const demotedErrors = countRuleErrors(demotedResult, demotionSample);
  const demotedWarnings = demotedResult.messages.filter(
    (message) =>
      message.severity === 1 &&
      message.ruleId === demotionSample.rule &&
      (!demotionSample.marker || message.message.includes(demotionSample.marker)),
  ).length;
  if (demotedErrors !== 0 || demotedWarnings === 0) {
    failures.push(
      `severity-demotion-guard: expected 0 errors and >=1 warning when den/invariants is demoted to warn, found ${demotedErrors} error(s) and ${demotedWarnings} warning(s)`,
    );
  }
}

// Prove that both provider YAML catalogs contribute distinct kinds to loadDeclaredProviderKinds.
const catalogTmp = mkdtempSync(path.join(os.tmpdir(), "den-provider-catalog-"));
try {
  const hostDir = path.join(catalogTmp, "lycaon/config/packs/painted-wolf/platform/host");
  mkdirSync(hostDir, { recursive: true });
  writeFileSync(path.join(hostDir, "provider-kinds.yaml"), "kinds:\n  shared_kind: {}\n  kinds_only: {}\n");
  writeFileSync(path.join(hostDir, "providers.yaml"), "providers:\n  - kind: shared_kind\n  - kind: providers_only\n");
  const loaded = loadDeclaredProviderKinds(catalogTmp);
  const expected = ["kinds_only", "providers_only", "shared_kind"];
  if (JSON.stringify(loaded) !== JSON.stringify(expected)) {
    failures.push(`provider-boundary catalog union: expected ${JSON.stringify(expected)}, got ${JSON.stringify(loaded)}`);
  }

  for (const omitted of ["provider-kinds.yaml", "providers.yaml"]) {
    const partialTmp = mkdtempSync(path.join(os.tmpdir(), "den-provider-partial-"));
    try {
      const partialHostDir = path.join(partialTmp, "lycaon/config/packs/painted-wolf/platform/host");
      mkdirSync(partialHostDir, { recursive: true });
      if (omitted !== "provider-kinds.yaml") {
        writeFileSync(path.join(partialHostDir, "provider-kinds.yaml"), "kinds:\n  kinds_only: {}\n");
      }
      if (omitted !== "providers.yaml") {
        writeFileSync(path.join(partialHostDir, "providers.yaml"), "providers:\n  - kind: providers_only\n");
      }
      let threw = false;
      try {
        loadDeclaredProviderKinds(partialTmp);
      } catch {
        threw = true;
      }
      if (!threw) {
        failures.push(`provider-boundary missing ${omitted}: expected loadDeclaredProviderKinds to throw`);
      }
    } finally {
      rmSync(partialTmp, { recursive: true, force: true });
    }
  }
} finally {
  rmSync(catalogTmp, { recursive: true, force: true });
}

if (failures.length > 0) {
  console.error(`Lint canary failed:\n  ${failures.join("\n  ")}`);
  process.exit(1);
}
console.log(`Lint canary: ${cases.length} seeded cases reported as expected.`);
