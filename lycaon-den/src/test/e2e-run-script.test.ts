import fs from "node:fs";
import os from "node:os";
import path from "node:path";
import { fileURLToPath } from "node:url";
import { afterEach, describe, expect, it } from "vitest";
import { runRepoScript } from "../../e2e/run-script.ts";

const tempDirs: string[] = [];

afterEach(() => {
  while (tempDirs.length > 0) {
    const dir = tempDirs.pop();
    if (dir) fs.rmSync(dir, { recursive: true, force: true });
  }
});

describe("e2e runRepoScript", () => {
  it("preserves script paths with spaces, verbatim argv, and env overrides without shell expansion", () => {
    const root = fs.mkdtempSync(path.join(os.tmpdir(), "pw-c7-e2e-"));
    tempDirs.push(root);
    const scriptsDir = path.join(root, "checkout with spaces", "scripts");
    fs.mkdirSync(scriptsDir, { recursive: true });
    const scriptPath = path.join(scriptsDir, "probe-argv.sh");
    fs.writeFileSync(
      scriptPath,
      [
        "#!/usr/bin/env bash",
        "set -euo pipefail",
        'printf "ENV=%s\\n" "${C7_TEST_ENV:-}"',
        'printf "ARGC=%d\\n" "$#"',
        'for arg in "$@"; do',
        '  printf "ARG=%s\\n" "$arg"',
        "done",
      ].join("\n"),
      { mode: 0o755 },
    );

    const args = [
      "--reuse-built",
      "arg with spaces",
      "$(printf injected)",
      "; uname -a",
      '"double"',
      "'single'",
    ];
    const output = String(
      runRepoScript("probe-argv.sh", args, {
        scriptsDir,
        envExtra: { C7_TEST_ENV: "isolated-value" },
        stdio: "pipe",
      }),
    );

    expect(process.env.C7_TEST_ENV).toBeUndefined();
    expect(output.trim().split("\n")).toEqual([
      "ENV=isolated-value",
      `ARGC=${args.length}`,
      ...args.map((arg) => `ARG=${arg}`),
    ]);
  });

  it("throws when the target script is missing", () => {
    const root = fs.mkdtempSync(path.join(os.tmpdir(), "pw-c7-e2e-"));
    tempDirs.push(root);
    expect(() =>
      runRepoScript("does-not-exist.sh", [], {
        scriptsDir: root,
        stdio: "pipe",
      }),
    ).toThrow();
  });

  it("replaces execSync shell string execution in desktop E2E drivers", () => {
    const e2eDir = path.resolve(path.dirname(fileURLToPath(import.meta.url)), "../../e2e");
    for (const file of [
      "reconnect.desktop.spec.ts",
      "portable-command-desktop.desktop.spec.ts",
    ]) {
      const source = fs.readFileSync(path.join(e2eDir, file), "utf8");
      expect(source).not.toContain("execSync");
      expect(source).toContain("runRepoScript");
    }
  });
});
