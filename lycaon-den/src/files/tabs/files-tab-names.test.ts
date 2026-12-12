import { describe, expect, it } from "vitest";
import { filesTabNames } from "./files-tab-names.ts";

describe("file tab names", () => {
  it("distinguishes duplicate names with parent suffixes across the complete open set", () => {
    const buffers = ["AGENTS.md", "lycaon-den/AGENTS.md", "packages/a/src/index.ts", "packages/b/src/index.ts", "README.md"].map(path => ({
      key: path, name: path.split("/").at(-1)!, path, rootId: "root", rootLabel: "repo",
    }));
    const names = filesTabNames(buffers);
    expect(buffers.map(buffer => names.get(buffer.key)?.qualifier)).toEqual(["repo", "lycaon-den", "a/src", "b/src", ""]);
    expect(names.get("AGENTS.md")?.label).toBe("AGENTS.md — repo");
    expect(filesTabNames([buffers[1]!]).get("lycaon-den/AGENTS.md")?.qualifier).toBe("");
  });

  it("keeps identical paths in different roots and worker views distinguishable", () => {
    const base = { name: "index.ts", path: "src/index.ts", rootLabel: "repo" };
    const names = filesTabNames([
      { ...base, key: "one", rootId: "root-one" }, { ...base, key: "two", rootId: "root-two" },
      { ...base, key: "worker", rootId: "root-one", source: "worker_job" as const, jobId: "job-one" },
    ]);
    expect(new Set([...names.values()].map(name => name.label)).size).toBe(3);
    expect(names.get("worker")?.qualifier).toContain("Worker job-one");
  });

  it("distinguishes a comparison from its working file and private copy", () => {
    const file = { name: "a", path: "a", rootId: "root", rootLabel: "repo" };
    const names = filesTabNames([
      { ...file, key: "project", kind: "text" },
      { ...file, key: "private", kind: "text", source: "worker_job" as const, workspaceKey: "ws", workerLabel: "Reviewer" },
      { ...file, key: "comparison", kind: "diff", source: "trust_change" as const },
    ]);
    expect(new Set([...names.values()].map(row => row.qualifier)).size).toBe(3);
    expect(names.get("private")?.qualifier).toContain("Reviewer");
    expect(names.get("comparison")?.qualifier).toContain("Trust");
  });

  it("names outside files by their host folders and path", () => {
    const outside = (rootId: string) => rootId === "outside";
    const names = filesTabNames([
      { key: "zshrc", name: ".zshrc", path: "Users/me/.zshrc", rootId: "outside", rootLabel: "Outside project" },
      { key: "repo", name: ".zshrc", path: "dotfiles/.zshrc", rootId: "root", rootLabel: "repo" },
    ], outside);
    expect(names.get("zshrc")?.path).toBe("/Users/me/.zshrc");
    expect(names.get("zshrc")?.qualifier).toBe("me");
    expect(names.get("repo")?.path).toBe("repo/dotfiles/.zshrc");
  });
});
