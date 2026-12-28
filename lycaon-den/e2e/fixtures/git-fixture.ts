import { execFileSync } from "node:child_process";

type FixtureGitIdentity = {
  name: string;
  email: string;
};

type FixtureGitOptions = {
  identity?: FixtureGitIdentity;
  env?: NodeJS.ProcessEnv;
};

const DEFAULT_FIXTURE_IDENTITY: FixtureGitIdentity = {
  name: "Fixture",
  email: "fixture@example.test",
};

const NULL_DEVICE = process.platform === "win32" ? "NUL" : "/dev/null";

/**
 * Builds an isolated Git environment for e2e fixture commands by stripping all
 * inherited GIT_* variables and disabling global/system configs and prompts.
 */
function sanitizedGitEnv(
  baseEnv: NodeJS.ProcessEnv = process.env,
  identity: FixtureGitIdentity = DEFAULT_FIXTURE_IDENTITY,
): NodeJS.ProcessEnv {
  const clean: NodeJS.ProcessEnv = {};
  for (const [key, value] of Object.entries(baseEnv)) {
    if (value === undefined || /^git_/i.test(key)) continue;
    clean[key] = value;
  }
  return {
    ...clean,
    GIT_CONFIG_NOSYSTEM: "1",
    GIT_CONFIG_GLOBAL: NULL_DEVICE,
    GIT_CONFIG_SYSTEM: NULL_DEVICE,
    GIT_TERMINAL_PROMPT: "0",
    GIT_AUTHOR_NAME: identity.name,
    GIT_AUTHOR_EMAIL: identity.email,
    GIT_COMMITTER_NAME: identity.name,
    GIT_COMMITTER_EMAIL: identity.email,
  };
}

/**
 * Runs a Git command inside `cwd` with a sanitized environment and explicit
 * fixture author/committer identity so host or caller Git state cannot leak.
 */
export function runFixtureGit(
  cwd: string,
  args: readonly string[],
  options?: FixtureGitOptions,
): string {
  const identity = options?.identity ?? DEFAULT_FIXTURE_IDENTITY;
  return execFileSync(
    "git",
    [
      "-C",
      cwd,
      "-c",
      `user.name=${identity.name}`,
      "-c",
      `user.email=${identity.email}`,
      ...args,
    ],
    {
      env: sanitizedGitEnv(options?.env ?? process.env, identity),
      encoding: "utf8",
      stdio: "pipe",
    },
  ).trim();
}
