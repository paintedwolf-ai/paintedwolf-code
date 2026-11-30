import { defineConfig } from "@playwright/test";

export default defineConfig({
  testDir: ".",
  projects: [{ name: "desktop", testMatch: "native-grounding.desktop.spec.ts" }],
  reporter: "list",
  workers: 1,
  timeout: 360_000,
});
