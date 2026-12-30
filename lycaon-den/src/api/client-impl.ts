import type { BackendConnection } from "../platform/connection/backend.ts";
import type { LycaonClient } from "./client.ts";
import { lycaonJson, type JsonRequestInit } from "./http.ts";
import { createSourceViewsClient } from "./source-views-client.ts";
import { createHostClient } from "./http-capabilities/host.ts";
import { createHomeStartsClient } from "./http-capabilities/home-starts.ts";
import { createSessionsClient } from "./http-capabilities/sessions.ts";
import { createWorkflowsClient } from "./http-capabilities/workflows.ts";
import { createProjectsClient } from "./http-capabilities/projects.ts";
import { createSourceClient } from "./http-capabilities/source.ts";
import { createSourceHistoryClient } from "./http-capabilities/source-history.ts";
import { createBriefingsClient } from "./http-capabilities/briefings.ts";
import { createDocumentsClient } from "./http-capabilities/documents.ts";
import { createSearchClient } from "./http-capabilities/search.ts";
import { createGitClient } from "./http-capabilities/git.ts";
import { createSecurityClient } from "./http-capabilities/security.ts";
import { createSettingsClient } from "./http-capabilities/settings.ts";
import { createExtensionsClient } from "./http-capabilities/extensions.ts";
import { createMcpClient } from "./http-capabilities/mcp.ts";
import { createStorageClient } from "./http-capabilities/storage.ts";
import { createWatchesClient } from "./http-capabilities/watches.ts";

/** Creates an HTTP client that attaches the connection bearer. */
export function createLycaonClient(connection: BackendConnection): LycaonClient {
  const j = <T>(path: string, init?: JsonRequestInit): Promise<T> =>
    lycaonJson<T>(connection, path, init);
  return {
    ...createSourceViewsClient(j),
    ...createHostClient(j),
    ...createHomeStartsClient(j),
    ...createSessionsClient(j, connection),
    ...createWorkflowsClient(j, connection),
    ...createProjectsClient(j),
    ...createSourceClient(j, connection),
    ...createSourceHistoryClient(j),
    ...createBriefingsClient(j),
    ...createDocumentsClient(j),
    ...createSearchClient(j, connection),
    ...createGitClient(j),
    ...createSecurityClient(j, connection),
    ...createSettingsClient(j),
    ...createExtensionsClient(j, connection),
    ...createMcpClient(j),
    ...createStorageClient(j, connection),
    ...createWatchesClient(j),
  } satisfies LycaonClient;
}
