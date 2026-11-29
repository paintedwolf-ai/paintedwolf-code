import { execFileSync } from "node:child_process";
import { readFile } from "node:fs/promises";
import path from "node:path";
import { expect, test } from "@playwright/test";

const selectors = [
  "GB08-DEN-01-grounded-navigable-link",
  "GB08-DEN-02-exempt-no-evidence-state",
  "GB08-DEN-03-host-added-labeled",
  "GB08-DEN-04-refused-typed-state",
  "GB08-DEN-05-withheld-note-absent",
  "GB08-DEN-empty-destination",
] as const;

const moduleName = "grounding.suites.gb08_presentation.native_desktop";
const inputs = {
  "--app": "GND_DEN_APP",
  "--desktop-sha256": "GND_DEN_APP_SHA256",
  "--engine": "GND_DEN_ENGINE",
  "--engine-sha256": "GND_DEN_ENGINE_SHA256",
  "--product-root": "GND_DEN_PRODUCT_ROOT",
  "--product-commit": "GND_DEN_PRODUCT_COMMIT",
} as const;

function required(name: string): string {
  const value = process.env[name];
  if (!value) throw new Error(`Required native input ${name} is missing.`);
  return value;
}

for (const selector of selectors) {
  test(selector, async ({}, info) => {
    const root = path.join(required("GND_DEN_EVIDENCE"), selector);
    const args = Object.entries(inputs).flatMap(([flag, name]) => [flag, required(name)]);
    execFileSync("xvfb-run", [
      "-a", "-s", "-screen 0 1280x900x24", "dbus-run-session", "--",
      "/usr/bin/python3", "-B", "-m", moduleName, ...args,
      "--selector", selector, "--output", root,
    ], {
      stdio: "inherit",
      env: { ...process.env, PYTHONPATH: required("GND_DEN_BENCHMARK_ROOT") },
    });
    const resultPath = path.join(root, "native-result.json");
    const result = JSON.parse(await readFile(resultPath, "utf8"));
    expect(result.case).toBe(selector);
    expect(result.headless_divergences).toEqual([]);
    expect(result.typed_api.passed).toBe(true);
    if (["grounded", "host_added", "empty"].includes(result.state)) {
      expect(result.opened_observation.editor_document.path).toBe("app.go");
    }
    expect(result.desktop.passed).toBe(true);
    await info.attach("typed receipts", { path: resultPath });
    await info.attach("native transcript", {
      path: path.join(root, "transcript", "native-den-linux.png"),
    });
    await info.attach("final desktop", { path: path.join(root, "final", "native-den-linux.png") });
  });
}
