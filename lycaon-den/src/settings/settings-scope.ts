import type { Project } from "../api/types.ts";
import { projectMatchesDir } from "../api/project-path.ts";

export type ResolvedSettingsScope =
  | { scope: "global"; projectId?: never }
  | { scope: "project"; projectId: string };

/** The scope a host value was read for; no project id means the device. */
export function storedSettingsScope(projectId: string | undefined): ResolvedSettingsScope {
  return projectId === undefined ? { scope: "global" } : { scope: "project", projectId };
}

export function settingsScopeKey(scope: ResolvedSettingsScope): string {
  return scope.projectId === undefined ? "global" : `project:${scope.projectId}`;
}

/** Names a setting so that an error shown elsewhere still says which project it belongs to. */
export function settingNameForScope(
  setting: string,
  scope: ResolvedSettingsScope,
  projects: readonly Project[],
): string {
  if (scope.projectId === undefined) return setting;
  const project = projects.find((entry) => entry.id === scope.projectId);
  const name = project?.name?.trim() || project?.roots[0]?.label;
  return name ? `${setting} (${name})` : setting;
}

export function findProjectSettingsScope(
  projectId: string | undefined,
  projects: readonly Project[],
): ResolvedSettingsScope | undefined {
  const id = projectId?.trim();
  return projects.some((entry) => entry.id === id) ? storedSettingsScope(id) : undefined;
}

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

function resolveProjectSettingsScope(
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
