// @vitest-environment node
import { execFileSync } from "node:child_process";
import { mkdtempSync, readFileSync, rmSync, writeFileSync, mkdirSync } from "node:fs";
import os from "node:os";
import path from "node:path";
import { afterEach, describe, expect, it } from "vitest";
import { runFixtureGit } from "../../e2e/fixtures/git-fixture.ts";

const tempDirs: string[] = [];

function makeTempDir(prefix: string): string {
  const dir = mkdtempSync(path.join(os.tmpdir(), prefix));
  tempDirs.push(dir);
  return dir;
}

function initDisposableRepo(prefix: string, filename: string, content: string): string {
  const dir = makeTempDir(prefix);
  writeFileSync(path.join(dir, filename), content);
  runFixtureGit(dir, ["init", "--quiet", "-b", "main"]);
  runFixtureGit(dir, ["add", filename]);
  runFixtureGit(dir, ["commit", "--quiet", "-m", `Seed ${filename}`]);
  return dir;
}

function lines(output: string): string[] {
  return output ? output.split("\n").filter(Boolean) : [];
}

function snapshotRepo(dir: string) {
  return {
    head: runFixtureGit(dir, ["rev-parse", "HEAD"]),
    commitCount: Number(runFixtureGit(dir, ["rev-list", "--count", "HEAD"])),
    staged: lines(runFixtureGit(dir, ["ls-files", "--stage"])),
    committed: lines(runFixtureGit(dir, ["ls-tree", "-r", "--name-only", "HEAD"])),
    status: runFixtureGit(dir, ["status", "--porcelain"]),
    indexBytes: readFileSync(path.join(dir, ".git", "index")),
  };
}

afterEach(() => {
  while (tempDirs.length > 0) {
    const dir = tempDirs.pop()!;
    rmSync(dir, { recursive: true, force: true });
  }
});

describe("e2e sanitized Git fixture helper", () => {
  it("seeds exact staged and committed inventory in a clean disposable repo", () => {
    const target = makeTempDir("pw-git-clean-");
    writeFileSync(path.join(target, "shared.txt"), "First line\nLast line\n");

    runFixtureGit(target, ["init", "--quiet", "-b", "main"]);
    runFixtureGit(target, ["add", "shared.txt"]);
    runFixtureGit(target, ["commit", "--quiet", "-m", "Seed"]);

    expect(lines(runFixtureGit(target, ["ls-files"]))).toEqual(["shared.txt"]);
    expect(lines(runFixtureGit(target, ["ls-tree", "-r", "--name-only", "HEAD"]))).toEqual(["shared.txt"]);
    expect(runFixtureGit(target, ["status", "--porcelain"])).toBe("");
    expect(runFixtureGit(target, ["log", "-1", "--format=%an <%ae>"])).toBe("Fixture <fixture@example.test>");
  });

  it("leaves a disposable caller repo completely unchanged when GIT_INDEX_FILE alone is inherited", () => {
    const caller = initDisposableRepo("pw-git-caller-idx-", "caller.txt", "caller content\n");
    const callerBefore = snapshotRepo(caller);

    const target = makeTempDir("pw-git-target-idx-");
    writeFileSync(path.join(target, "shared.txt"), "target content\n");

    const poisonedEnv: NodeJS.ProcessEnv = {
      PATH: process.env.PATH,
      HOME: makeTempDir("pw-git-clean-home-"),
      GIT_INDEX_FILE: path.join(caller, ".git", "index"),
    };

    runFixtureGit(target, ["init", "--quiet", "-b", "main"], { env: poisonedEnv });
    runFixtureGit(target, ["add", "shared.txt"], { env: poisonedEnv });
    runFixtureGit(target, ["commit", "--quiet", "-m", "Seed target"], { env: poisonedEnv });

    expect(lines(runFixtureGit(target, ["ls-files"]))).toEqual(["shared.txt"]);
    expect(lines(runFixtureGit(target, ["ls-tree", "-r", "--name-only", "HEAD"]))).toEqual(["shared.txt"]);
    expect(runFixtureGit(target, ["status", "--porcelain"])).toBe("");

    const callerAfter = snapshotRepo(caller);
    expect(callerAfter.head).toBe(callerBefore.head);
    expect(callerAfter.commitCount).toBe(callerBefore.commitCount);
    expect(callerAfter.staged).toEqual(callerBefore.staged);
    expect(callerAfter.committed).toEqual(callerBefore.committed);
    expect(callerAfter.status).toBe("");
    expect(callerAfter.indexBytes.equals(callerBefore.indexBytes)).toBe(true);

    // Also resist GIT_INDEX_FILE inherited directly via process.env with no explicit env override.
    const inheritedTarget = makeTempDir("pw-git-target-inherited-");
    writeFileSync(path.join(inheritedTarget, "inherited.txt"), "inherited content\n");
    const previousIndex = process.env.GIT_INDEX_FILE;
    process.env.GIT_INDEX_FILE = path.join(caller, ".git", "index");
    try {
      runFixtureGit(inheritedTarget, ["init", "--quiet", "-b", "main"]);
      runFixtureGit(inheritedTarget, ["add", "inherited.txt"]);
      runFixtureGit(inheritedTarget, ["commit", "--quiet", "-m", "Seed inherited"]);
    } finally {
      if (previousIndex === undefined) delete process.env.GIT_INDEX_FILE;
      else process.env.GIT_INDEX_FILE = previousIndex;
    }
    expect(lines(runFixtureGit(inheritedTarget, ["ls-files"]))).toEqual(["inherited.txt"]);
    expect(snapshotRepo(caller).indexBytes.equals(callerBefore.indexBytes)).toBe(true);
  });

  it("ignores inherited Git routing variables pointing at a disposable decoy repo", () => {
    const caller = initDisposableRepo("pw-git-caller-route-", "caller.txt", "caller content\n");
    const callerBefore = snapshotRepo(caller);

    const target = makeTempDir("pw-git-target-route-");
    writeFileSync(path.join(target, "shared.txt"), "target content\n");

    const callerGitDir = path.join(caller, ".git");
    const poisonedEnv: NodeJS.ProcessEnv = {
      PATH: process.env.PATH,
      HOME: makeTempDir("pw-git-clean-home-"),
      GIT_DIR: callerGitDir,
      GIT_WORK_TREE: caller,
      GIT_COMMON_DIR: callerGitDir,
      GIT_OBJECT_DIRECTORY: path.join(callerGitDir, "objects"),
    };

    runFixtureGit(target, ["init", "--quiet", "-b", "main"], { env: poisonedEnv });
    runFixtureGit(target, ["add", "shared.txt"], { env: poisonedEnv });
    runFixtureGit(target, ["commit", "--quiet", "-m", "Seed target"], { env: poisonedEnv });

    expect(lines(runFixtureGit(target, ["ls-files"]))).toEqual(["shared.txt"]);
    expect(lines(runFixtureGit(target, ["ls-tree", "-r", "--name-only", "HEAD"]))).toEqual(["shared.txt"]);
    expect(Number(runFixtureGit(target, ["rev-list", "--count", "HEAD"]))).toBe(1);

    const callerAfter = snapshotRepo(caller);
    expect(callerAfter.head).toBe(callerBefore.head);
    expect(callerAfter.commitCount).toBe(1);
    expect(callerAfter.committed).toEqual(["caller.txt"]);
    expect(callerAfter.status).toBe("");
    expect(callerAfter.indexBytes.equals(callerBefore.indexBytes)).toBe(true);
  });

  it("ignores malformed disposable HOME gitconfig and hostile GIT_CONFIG_* overrides", () => {
    const fakeHome = makeTempDir("pw-git-bad-home-");
    const xdgConfig = path.join(fakeHome, ".config");
    mkdirSync(path.join(xdgConfig, "git"), { recursive: true });
    writeFileSync(path.join(fakeHome, ".gitconfig"), "[user\n\tname = broken\n[commit]\n\tgpgsign = true\n");
    writeFileSync(path.join(xdgConfig, "git", "config"), "[broken\n");

    const target = makeTempDir("pw-git-target-home-");
    writeFileSync(path.join(target, "shared.txt"), "target content\n");

    // Control: unsanitized git fails when reading the malformed disposable HOME/.gitconfig.
    const rawBadEnv: NodeJS.ProcessEnv = {
      PATH: process.env.PATH,
      HOME: fakeHome,
      XDG_CONFIG_HOME: xdgConfig,
      GIT_CONFIG_NOSYSTEM: "1",
    };
    expect(() =>
      execFileSync("git", ["-C", target, "init", "--quiet"], { env: rawBadEnv, stdio: "pipe" }),
    ).toThrow();

    // Sanitized fixture git succeeds with hostile config vars and malformed HOME.
    const hostileEnv: NodeJS.ProcessEnv = {
      ...rawBadEnv,
      GIT_CONFIG_PARAMETERS: "'commit.gpgsign=true'",
      GIT_CONFIG_COUNT: "1",
      GIT_CONFIG_KEY_0: "commit.gpgsign",
      GIT_CONFIG_VALUE_0: "true",
    };
    runFixtureGit(target, ["init", "--quiet", "-b", "main"], { env: hostileEnv });
    runFixtureGit(target, ["add", "shared.txt"], { env: hostileEnv });
    runFixtureGit(target, ["commit", "--quiet", "-m", "Seed target"], { env: hostileEnv });

    expect(lines(runFixtureGit(target, ["ls-files"]))).toEqual(["shared.txt"]);
    expect(lines(runFixtureGit(target, ["ls-tree", "-r", "--name-only", "HEAD"]))).toEqual(["shared.txt"]);
    expect(runFixtureGit(target, ["log", "-1", "--format=%an <%ae>"])).toBe("Fixture <fixture@example.test>");
  });
});
