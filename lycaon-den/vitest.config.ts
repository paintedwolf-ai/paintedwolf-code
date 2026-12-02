import path from "node:path";
import { fileURLToPath } from "node:url";
import { defineConfig } from "vitest/config";
import solid from "@solidjs/vite-plugin";
import {
  VITEST_DEFAULT_TIMEOUT_MS,
  VITEST_HOOK_TIMEOUT_MS,
} from "./src/test/vitest-timeouts.ts";

const denRoot = path.dirname(fileURLToPath(import.meta.url));
const repoRoot = path.resolve(denRoot, "..");

function maxWorkers(): number {
  const workers = Number(process.env.PW_VITEST_MAX_WORKERS);
  if (!Number.isInteger(workers) || workers < 1) {
    throw new Error("Verification admission must set PW_VITEST_MAX_WORKERS to a positive integer");
  }
  return workers;
}

export default defineConfig({
  plugins: [solid()],
  server: {
    fs: {
      allow: [denRoot, repoRoot],
    },
  },
  test: {
    globals: true,
    maxWorkers: maxWorkers(),
    testTimeout: VITEST_DEFAULT_TIMEOUT_MS,
    hookTimeout: VITEST_HOOK_TIMEOUT_MS,
    setupFiles: ["./vitest.setup.ts"],
    // The Solid plugin adds the browser condition, which externals would
    // resolve through Node; MSW's node entries are null under it.
    server: { deps: { inline: ["msw", "@mswjs/interceptors"] } },
    projects: [
      {
        extends: true,
        test: {
          name: "model",
          // Vitest defaults to Node. An explicit setting opts this project into
          // Solid's server runtime, where client state and effects do not run.
          include: ["src/**/*.test.ts"],
        },
      },
      {
        extends: true,
        test: {
          name: "dom",
          environment: "jsdom",
          include: ["src/**/*.test.tsx"],
        },
      },
    ],
    coverage: {
      provider: "v8",
      reporter: ["text", "json-summary"],
      include: [
        "src/api/**/*.ts",
        "src/store/**/*.ts",
        "src/settings/**/*.ts",
        "src/workflow/**/*.ts",
        "src/chat/tool/tool-part-model.ts",
        "src/chat/workflow/workflow-spans.ts",
        "src/chat/composer/composer-rules.ts",
        "src/chat/transcript/projection/transcript-items.ts",
        "src/chat/transcript/projection/transcript-item-order.ts",
        "src/chat/transcript/projection/transcript-display-projection.ts",
        "src/platform/connection/backend.ts",
        "src/platform/persistence/app-state.ts",
        "src/platform/persistence/app-state-parse.ts",
      ],
      exclude: [
        "src/**/*.test.ts",
        "src/api/mocks/**",
      ],
      // Floors live in scripts/coverage-policy.json and are enforced by
      // den:coverage-check and den:coverage:changes.
    },
  },
});
