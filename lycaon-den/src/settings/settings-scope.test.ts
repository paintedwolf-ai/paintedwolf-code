import { describe, expect, it } from "vitest";
import { wireProject } from "../api/mocks/project-fixture.ts";
import {
  resolveEditorSettingsScope,
  resolveGlobalSettingsScope,
  resolveProjectSettingsScopeById,
} from "./settings-scope.ts";

describe("settings scope", () => {
  it("resolves device settings globally even when project context is present", () => {
    const projects = [wireProject("/tmp/project", "project-1")];
    expect(resolveGlobalSettingsScope()).toEqual({ scope: "global" });
    expect(resolveEditorSettingsScope(false, undefined, [])).toEqual({
      scope: "global",
    });
    expect(resolveEditorSettingsScope(false, "/tmp/project", projects, "project-1")).toEqual({
      scope: "global",
    });
  });

  it("resolves project settings by authoritative project id without falling back to projectDir", () => {
    const projects = [
      wireProject("/tmp/project-a", "project-a"),
      wireProject("/tmp/project-b", "project-b"),
    ];
    expect(resolveProjectSettingsScopeById("project-b", projects)).toEqual({
      scope: "project",
      projectId: "project-b",
    });
    expect(resolveEditorSettingsScope(true, "/tmp/project-a", projects, "project-b")).toEqual({
      scope: "project",
      projectId: "project-b",
    });
  });

  it("rejects blank or unknown project ids without falling back to another project", () => {
    const projects = [wireProject("/tmp/project-a", "project-a")];
    expect(() => resolveProjectSettingsScopeById("", projects)).toThrow();
    expect(() => resolveProjectSettingsScopeById("project-missing", projects)).toThrow();
    expect(() =>
      resolveEditorSettingsScope(true, "/tmp/project-a", projects, ""),
    ).toThrow();
    expect(() =>
      resolveEditorSettingsScope(true, "/tmp/project-a", projects, "project-missing"),
    ).toThrow();
  });

  it("resolves project settings by registry path when projectId is omitted", () => {
    const projects = [wireProject("/tmp/project", "project-1")];
    expect(resolveEditorSettingsScope(true, "/tmp/project/", projects)).toEqual({
      scope: "project",
      projectId: "project-1",
    });
  });

  it("rejects missing project context", () => {
    expect(() => resolveEditorSettingsScope(true, undefined, [])).toThrow();
  });

  it("rejects unregistered project paths", () => {
    expect(() => resolveEditorSettingsScope(true, "/tmp/missing", [])).toThrow();
  });
});
