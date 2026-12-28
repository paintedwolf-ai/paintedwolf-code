import { expect } from "@playwright/test";
import {
  apiConfig,
  apiJson,
  bootstrapChatSession,
  expectShellReady,
  projectE2e as test,
  seedAppState,
} from "./helpers.ts";
import { runRepoScript } from "./run-script.ts";

test.describe("reconnect desktop", () => {
  test("kill sidecar → offline → restart → reconnected", async ({ page, request }) => {
    await seedAppState(page);
    // An open project's event stream is what retries the engine after it returns.
    const project = await bootstrapChatSession(page, request);
    const { apiUrl } = apiConfig();

    const shell = page.getByTestId("shell");
    let sidecarStopped = false;
    try {
      runRepoScript("e2e-sidecar-stop.sh");
      sidecarStopped = true;
      // A window that already connected stays open offline instead of stopping.
      await expect(shell).toHaveAttribute("data-sidecar-status", /^(reconnecting|disconnected)$/, { timeout: 30_000 });
      await expect(page.getByTestId("critical-stop")).toHaveCount(0);

      runRepoScript("e2e-sidecar-bg.sh", ["--reuse-built"]);
      sidecarStopped = false;
      await expect(shell).toHaveAttribute("data-sidecar-status", "connected", { timeout: 60_000 });
      await expectShellReady(page);

      // Verify a live operation succeeds against the restarted sidecar.
      const created = await apiJson<{ id: string }>(request, "POST", "/v1/sessions", {
        project_id: project.id,
        posture: "build",
      });
      expect(created.id).toBeTruthy();
    } finally {
      if (sidecarStopped) {
        runRepoScript("e2e-sidecar-bg.sh", ["--reuse-built"]);
        await expect.poll(async () => {
          const health = await request.get(`${apiUrl}/health`).catch(() => undefined);
          return health?.ok() ?? false;
        }, { timeout: 60_000 }).toBe(true);
      }
    }
  });
});
