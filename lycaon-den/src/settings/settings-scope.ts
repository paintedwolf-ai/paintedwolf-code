import type { Project } from "../api/types.ts";
import { projectMatchesDir } from "../api/project-path.ts";

export type ResolvedSettingsScope =
  | { scope: "global"; projectId?: never }
  | { scope: "project"; projectId: string };

export function resolveGlobalSettingsScope(): ResolvedSettingsScope {
  return { scope: "global" };
}

export function resolveProjectSettingsScopeById(
  projectId: string | undefined,
  projects: readonly Project[],
): ResolvedSettingsScope {
  const id = projectId?.trim();
  if (!id) {
    throw new Error("Project settings require a project.");
  }
  const project = projects.find((entry) => entry.id === id);
  if (!project) {
    throw new Error(`Project settings cannot resolve project ${id}.`);
  }
  return { scope: "project", projectId: project.id };
}

export function resolveProjectSettingsScope(
  projectDir: string | undefined,
  projects: readonly Project[],
): ResolvedSettingsScope {
  if (!projectDir) {
    throw new Error("Project settings require a project directory.");
  }
  const projectId = projects.find((project) => projectMatchesDir(project, projectDir))?.id;
  if (!projectId) {
    throw new Error(`Project settings cannot resolve ${projectDir}.`);
  }
  return { scope: "project", projectId };
}

export function resolveEditorSettingsScope(
  alwaysProjectScope: boolean | undefined,
  projectDir: string | undefined,
  projects: readonly Project[],
  projectId?: string,
): ResolvedSettingsScope {
  if (alwaysProjectScope) {
    if (projectId !== undefined) {
      return resolveProjectSettingsScopeById(projectId, projects);
    }
    return resolveProjectSettingsScope(projectDir, projects);
  }
  return resolveGlobalSettingsScope();
}
