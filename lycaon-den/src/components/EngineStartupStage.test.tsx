import { updateFixture, stagedFixture } from "../settings/system/update-test-fixture.ts";
import { readSourceText } from "../test/stylesheet-source.ts";

import { flush } from "solid-js";
import { join } from "node:path";
import { fireEvent, render, screen, waitFor } from "@solidjs/testing-library";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import {
  clearEngineStartupProgress,
  noteEngineStartupProgress,
} from "../platform/connection/engine-startup.ts";
import { nativeUpdateState as sharedUpdates } from "../settings/system/update-state.ts";
import { EngineStartupStage } from "./EngineStartupStage.tsx";


const checkNativeUpdate = vi.fn();
const installNativeUpdate = vi.fn();
let updateStartupPending = false;
const nativeUpdateState = () => updateFixture({ automatic_updates_enabled: false, startup_pending: updateStartupPending });
vi.mock("../settings/system/update-service.ts", () => ({
  nativeUpdateService: {
    getState: async () => nativeUpdateState(),
    subscribe: async () => () => {},
    check: () => checkNativeUpdate(),
    download: (release: string) => installNativeUpdate(release),
  },
}));

const cancelBackendStart = vi.fn();
const saveStartupDiagnosticsBundle = vi.fn();

vi.mock("../platform/connection/backend.ts", () => ({
  cancelBackendStart: () => cancelBackendStart(),
}));

vi.mock("../settings/system/diagnostics-export.ts", () => ({
  saveStartupDiagnosticsBundle: () => saveStartupDiagnosticsBundle(),
}));

vi.mock("../platform/runtime.ts", async (importOriginal) => ({
  ...(await importOriginal<typeof import("../platform/runtime.ts")>()),
  usesCustomWindowChrome: () => true,
  tauriDragRegionProps: (options?: { deep?: boolean }) => ({
    "data-tauri-drag-region": options?.deep ? "deep" : "",
  }),
}));

const componentsCss = readSourceText(
  join(import.meta.dirname, "..", "global-components.css"),
  "utf8",
);

const base = {
  protocol: 1,
  status: "starting" as const,
  phase: "providers" as const,
  pid: 42,
  sequence: 4,
  elapsed_ms: 9_400,
  silence_ms: 0,
};

describe("EngineStartupStage", () => {
  it("shows the native update decision before any engine progress exists", async () => {
    updateStartupPending = true;
    const stop = sharedUpdates.mount();
    try {
      await waitFor(() => expect(sharedUpdates.state()?.startup_pending).toBe(true));
      render(() => <EngineStartupStage />);
      expect(screen.getByTestId("update-startup")).toBeTruthy();
      expect(screen.queryByTestId("engine-startup")).toBeNull();
    } finally {
      await sharedUpdates.run(async () => updateFixture({ startup_pending: false }));
      stop();
    }
  });
  beforeEach(() => {
    updateStartupPending = false;
    checkNativeUpdate.mockReset();
    installNativeUpdate.mockReset();
    checkNativeUpdate.mockResolvedValue(nativeUpdateState());
    installNativeUpdate.mockResolvedValue(stagedFixture());

    cancelBackendStart.mockReset();
    cancelBackendStart.mockResolvedValue(true);
    saveStartupDiagnosticsBundle.mockReset();
    saveStartupDiagnosticsBundle.mockResolvedValue({
      kind: "saved",
      path: "/tmp/startup.zip",
    });
    clearEngineStartupProgress();
  });

  afterEach(() => clearEngineStartupProgress());

  it("shows live semantic progress without presenting a failure", () => {
    noteEngineStartupProgress(base);
    render(() => <EngineStartupStage />);

    const stage = screen.getByTestId("engine-startup");
    expect(stage.getAttribute("data-status")).toBe("starting");
    expect(screen.getByTestId("engine-startup-phase").textContent).toBe(
      "Loading AI providers",
    );
    expect(screen.getByTestId("engine-startup-phase").getAttribute("role")).toBe(
      "status",
    );
    expect(screen.queryByTestId("engine-startup-stop")).toBeNull();
  });

  it("drags the window from the startup copy while its controls stay clickable", () => {
    noteEngineStartupProgress({ ...base, elapsed_ms: 30_000 });
    render(() => <EngineStartupStage />);

    expect(
      screen.getByTestId("engine-startup").getAttribute("data-tauri-drag-region"),
    ).toBe("deep");
    expect(componentsCss).toMatch(
      /\.den-engine-startup\[data-tauri-drag-region\][\s\S]*?-webkit-app-region:\s*drag/,
    );
    expect(componentsCss).toMatch(
      /\.den-engine-startup__actions\s*\{[\s\S]*?-webkit-app-region:\s*no-drag/,
    );
  });

  it("offers cancellation for a long startup that is still reporting progress", () => {
    noteEngineStartupProgress({ ...base, elapsed_ms: 30_000 });
    render(() => <EngineStartupStage />);

    expect(screen.getByTestId("engine-startup-stop")).toBeTruthy();
    expect(screen.getByTestId("engine-startup").textContent).toContain(
      "making progress",
    );
  });

  it("keeps waiting on a stalled child and offers explicit controls", async () => {
    noteEngineStartupProgress({
      ...base,
      status: "stalled",
      sequence: 5,
      elapsed_ms: 15_000,
      silence_ms: 5_100,
    });
    render(() => <EngineStartupStage />);

    expect(screen.getByTestId("engine-startup").textContent).toContain(
      "Waiting will continue until you choose to stop it.",
    );
    fireEvent.click(screen.getByTestId("engine-startup-stop"));
    await waitFor(() => expect(cancelBackendStart).toHaveBeenCalledOnce());
  });

  it("updates while the engine never becomes ready and automatic checks are off", async () => {
    noteEngineStartupProgress({ ...base, status: "stalled", silence_ms: 5_100 });
    render(() => <EngineStartupStage />);
    expect(screen.getByTestId("recovery-updates")).toBeTruthy();
    await waitFor(() => expect((screen.getByTestId("updates-check-now") as HTMLButtonElement).disabled).toBe(false));
    fireEvent.click(screen.getByTestId("updates-check-now"));
    flush();
    expect(checkNativeUpdate).toHaveBeenCalledOnce();
    await waitFor(() => expect((screen.getByTestId("updates-install") as HTMLButtonElement).disabled).toBe(false));
    fireEvent.click(screen.getByTestId("updates-install"));
    await waitFor(() => expect(installNativeUpdate).toHaveBeenCalledWith("release-1"));
    expect(cancelBackendStart).not.toHaveBeenCalled();
  });

  it("saves offline startup diagnostics while the child is stalled", async () => {
    noteEngineStartupProgress({
      ...base,
      status: "stalled",
      sequence: 5,
      silence_ms: 5_100,
    });
    render(() => <EngineStartupStage />);

    fireEvent.click(screen.getByTestId("engine-startup-save"));
    await waitFor(() => {
      expect(saveStartupDiagnosticsBundle).toHaveBeenCalledOnce();
      expect(screen.getByTestId("engine-startup-status").textContent).toContain(
        "Saved to /tmp/startup.zip.",
      );
    });
  });

  it("shows export feedback during pending startup update and clears or ignores stale completion across phase change", async () => {
    vi.useFakeTimers();
    updateStartupPending = true;
    const stop = sharedUpdates.mount();
    try {
      await Promise.resolve();
      await Promise.resolve();
      flush();
      expect(sharedUpdates.state()?.startup_pending).toBe(true);
      render(() => <EngineStartupStage />);
      await vi.advanceTimersByTimeAsync(30_000);
      flush();

      const saveBtn = screen.getByTestId("update-startup-save");

      saveStartupDiagnosticsBundle.mockResolvedValueOnce({ kind: "saved", path: "/tmp/update-diag.zip" });
      fireEvent.click(saveBtn);
      await Promise.resolve();
      await Promise.resolve();
      flush();
      expect(screen.getByTestId("engine-startup-status").textContent).toContain("/tmp/update-diag.zip");

      saveStartupDiagnosticsBundle.mockResolvedValueOnce({ kind: "failed", detail: "disk full" });
      fireEvent.click(saveBtn);
      await Promise.resolve();
      await Promise.resolve();
      flush();
      expect(screen.getByTestId("engine-startup-status").textContent).toContain("disk full");

      // Start a delayed export, then transition out of startup_pending before it resolves.
      let resolveDelayed!: (value: { kind: "failed"; detail: string }) => void;
      saveStartupDiagnosticsBundle.mockImplementationOnce(
        () => new Promise((resolve) => {
          resolveDelayed = resolve;
        }),
      );
      fireEvent.click(saveBtn);
      flush();

      await sharedUpdates.run(async () => updateFixture({ startup_pending: false }));
      noteEngineStartupProgress({ ...base, status: "stalled", silence_ms: 5_100 });
      flush();
      expect(screen.getByTestId("engine-startup")).toBeTruthy();
      expect(screen.queryByTestId("engine-startup-status")).toBeNull();

      // Resolving the earlier phase's export must not leak status onto the new phase.
      resolveDelayed({ kind: "failed", detail: "stale phase failure" });
      await Promise.resolve();
      await Promise.resolve();
      flush();
      expect(screen.queryByTestId("engine-startup-status")).toBeNull();
      const engineSaveBtn = screen.getByTestId("engine-startup-save");
      expect(engineSaveBtn instanceof HTMLButtonElement && engineSaveBtn.disabled).toBe(false);
    } finally {
      vi.useRealTimers();
      await sharedUpdates.run(async () => updateFixture({ startup_pending: false }));
      stop();
    }
  });
});
