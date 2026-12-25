import { execFileSync, type ExecFileSyncOptions } from "node:child_process";
import path from "node:path";
import { fileURLToPath } from "node:url";

export const defaultScriptsDir = path.resolve(
  path.dirname(fileURLToPath(import.meta.url)),
  "../../scripts",
);

export type RunRepoScriptOptions = {
  scriptsDir?: string;
  envExtra?: Record<string, string>;
  stdio?: ExecFileSyncOptions["stdio"];
};

export function runRepoScript(
  name: string,
  args: readonly string[] = [],
  options: RunRepoScriptOptions = {},
): Buffer | string | null {
  const dir = options.scriptsDir ?? defaultScriptsDir;
  const scriptPath = path.join(dir, name);
  const env = options.envExtra
    ? { ...process.env, ...options.envExtra }
    : process.env;
  return execFileSync("bash", [scriptPath, ...args], {
    stdio: options.stdio ?? "inherit",
    env,
  });
}
