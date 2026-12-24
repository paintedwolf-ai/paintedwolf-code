import { expect } from "@playwright/test";
import { bootstrapChatSession, expectShellReady, projectE2e as test, seedAppState } from "./helpers.ts";
import { runRepoScript } from "./run-script.ts";

test.describe("reconnect desktop", () => {
  test("kill sidecar → offline → restart → reconnected", async ({ page }) => {
    await seedAppState(page);
    // An open project's event stream is what retries the engine after it returns.
    await bootstrapChatSession(page);

    const shell = page.getByTestId("shell");
    runRepoScript("e2e-sidecar-stop.sh");
    // A window that already connected stays open offline instead of stopping.
    await expect(shell).toHaveAttribute("data-sidecar-status", /^(reconnecting|disconnected)$/, { timeout: 30_000 });
    await expect(page.getByTestId("critical-stop")).toHaveCount(0);

    runRepoScript("e2e-sidecar-bg.sh", ["--reuse-built"]);
    await expect(shell).toHaveAttribute("data-sidecar-status", "connected", { timeout: 60_000 });
    await expectShellReady(page);
  });
});
