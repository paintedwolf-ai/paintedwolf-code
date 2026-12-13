// Preload in the rehearsal so Tauri runs its ordinary frontend build.
const { basename } = require("node:path");
const { getHeapStatistics } = require("node:v8");
const { isMainThread } = require("node:worker_threads");

const phase = basename(process.argv[1] ?? "", ".js");
if (isMainThread && (phase === "tsc" || phase === "vite")) {
  const heapMiB = getHeapStatistics().heap_size_limit / (1024 * 1024);
  console.error(`${phase} V8 heap limit ${heapMiB} MiB`);
  process.on("exit", () => {
    console.error(`${phase} peak RSS ${process.resourceUsage().maxRSS} KiB`);
  });
}
