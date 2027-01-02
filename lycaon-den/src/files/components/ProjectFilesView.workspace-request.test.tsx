import {
  PROJECT, ROOTS, deferred, resetProjectFilesViewTest, sourceWorkspace, waitForFilesStageReady,
} from "./project-files-view-test-harness.ts";
import { render, screen } from "@solidjs/testing-library";
import { createSignal, flush } from "solid-js";
import { beforeEach, expect, it, vi } from "vitest";
import { getLycaonClient } from "../../platform/connection/app-connection.ts";
import { createAppStore } from "../../store/app-state.ts";
import { required } from "../../test/at.ts";
import { stubFilesClient } from "../../test/source-client-fixture.ts";
import { ResidentPresenceProvider } from "../../ui/resident-presence-context.tsx";
import type { ResidentPresence } from "../../ui/resident-surfaces.ts";
import { setSidebarScope } from "../review/review-pane.ts";
import { resolveScope } from "../tree/scope-resolution.ts";
import { ProjectFilesView } from "./ProjectFilesView.tsx";

beforeEach(resetProjectFilesViewTest);

it("joins the pending chat workspace request when Files becomes active", async () => {
  const appStore = createAppStore();
  const sessionId = "review-chat";
  appStore.actions.setSidecarStatus("connected");
  appStore.actions.setCurrentSession({
    mode: "agent",
    started: true,
    root_session_id: sessionId,
    id: sessionId,
    owner_person_id: "00000000-0000-4000-8000-000000000002",
    project_id: PROJECT,
    workspace_path: "/tmp/project",
    title: "Review",
    posture: "build",
    status: "idle",
    created_at: "t",
    activity_at: "t",
    updated_at: "t",
  });
  setSidebarScope(PROJECT, { kind: "session" });
  const pending = deferred<ReturnType<typeof sourceWorkspace>>();
  const getSourceWorkspace = vi.fn(() => pending.promise);
  const client = stubFilesClient({ ...required(getLycaonClient()), getSourceWorkspace });
  const [presence, setPresence] = createSignal<ResidentPresence>("idle");
  render(() => (
    <ResidentPresenceProvider presence={presence()}>
      <ProjectFilesView projectId={PROJECT} appStore={appStore} roots={ROOTS} client={client} />
    </ResidentPresenceProvider>
  ));
  expect(getSourceWorkspace).not.toHaveBeenCalled();
  const review = resolveScope(PROJECT, client, { sessionId, title: "Review", sessionScoped: false });
  expect(getSourceWorkspace).toHaveBeenCalledExactlyOnceWith(PROJECT, sessionId);
  setPresence("active");
  flush();
  const roots = ROOTS.map(root => ({ ...root, path: "/pending-chat" }));
  pending.resolve(sourceWorkspace("workspace-1", roots));
  await review;
  await waitForFilesStageReady();
  expect(screen.getByTestId("files-root-summary-path").textContent).toBe("/pending-chat");
  expect(getSourceWorkspace).toHaveBeenCalledExactlyOnceWith(PROJECT, sessionId);
});
