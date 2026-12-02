import { render, screen, waitFor } from "@solidjs/testing-library";
import { createSignal } from "solid-js";
import { expect, it, vi } from "vitest";
import type { ExtensionsCatalogView } from "../../api/types.ts";
import { createAppStore } from "../../store/app-state.ts";
import { ProjectExtensionsView } from "./ProjectExtensionsView.tsx";

const client = vi.hoisted(() => ({ getExtensionsCatalog: vi.fn() }));
vi.mock("../../platform/connection/app-connection.ts", async (importOriginal) => ({
  ...await importOriginal<typeof import("../../platform/connection/app-connection.ts")>(),
  getLycaonClient: () => client,
}));

const catalog: ExtensionsCatalogView = {
  revision: "catalog",
  packs: [],
  meta_packs: [],
  diagnostics: [],
  units: [],
  desired: { format: 1, packs: [], disabled: [], own: {} },
  desired_path: ".lycaon/extensions.yaml",
  ok: true,
};

it("reveals the project stage only when its current extension catalog settles", async () => {
  const requests = new Map<string, (value: ExtensionsCatalogView) => void>();
  client.getExtensionsCatalog.mockImplementation((projectId: string) =>
    new Promise<ExtensionsCatalogView>((resolve) => { requests.set(projectId, resolve); }),
  );
  const [projectId, setProjectId] = createSignal("project-a");
  const appStore = createAppStore();
  render(() => <ProjectExtensionsView projectId={projectId()} appStore={appStore} />);

  const stage = screen.getByTestId("browse-stage-panel");
  await waitFor(() => expect(requests.has("project-a")).toBe(true));
  setProjectId("project-b");
  await waitFor(() => expect(requests.has("project-b")).toBe(true));

  requests.get("project-a")!(catalog);
  await new Promise(requestAnimationFrame);
  await new Promise(requestAnimationFrame);
  expect(stage.getAttribute("data-boot")).toBe("pending");

  requests.get("project-b")!(catalog);
  await waitFor(() => expect(stage.getAttribute("data-boot")).toBe("ready"));
});
