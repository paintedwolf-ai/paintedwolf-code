import { flush } from "solid-js";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

const isTauriRuntime = vi.fn(() => true);
const invoke = vi.fn(async (_cmd: string, _args: unknown) => true);
const buildAppMenuSpec = vi.fn();

vi.mock("../runtime.ts", async (importOriginal) => ({
  ...(await importOriginal<typeof import("../runtime.ts")>()),
  isTauriRuntime: () => isTauriRuntime(),
}));

vi.mock("@tauri-apps/api/core", () => ({
  invoke: (cmd: string, args: unknown) => invoke(cmd, args),
}));

vi.mock("../../shortcuts/app-menu-model.ts", () => ({
  buildAppMenuSpec: (opts: unknown) => buildAppMenuSpec(opts),
}));

let menuListener: ((event: { payload: unknown }) => void) | null = null;
vi.mock("../windows/window-channel.ts", () => ({
  listenHostEvent: async (
    _event: string,
    handler: (event: { payload: unknown }) => void,
  ) => {
    menuListener = handler;
    return () => {
      menuListener = null;
    };
  },
}));

const {
  activateAppMenuCommand,
  attachAppMenuCommands,
  invalidateAppMenuProjection,
  nativeAppMenuProjection,
  publishNativeAppMenu,
  resetAppMenuForTests,
} = await import("./app-menu.ts");
const { setShortcutPlatformForTests } = await import("../../shortcuts/platform.ts");
const { seedStockFrame, stockBindingId, stockId } = await import(
  "../../contributions/stock-frame-test.ts"
);
const { resetContributionStoreForTest } = await import("../../contributions/contribution-store.ts");
const { claimShortcutBoundary } = await import("../../shortcuts/dispatcher.ts");

const specA = [{ menu: "file", title: "File", groups: [] }];
const specB = [{ menu: "file", title: "Fichier", groups: [] }];

// The native menu bar is the default surface; tests that need the in-window
// surface set Linux themselves. Pinning it keeps the host's user agent out.
beforeEach(() => setShortcutPlatformForTests("macos"));
afterEach(() => setShortcutPlatformForTests(null));

async function publishCurrentMenu(overrides: Record<string, string> | null = null): Promise<void> {
  const projection = nativeAppMenuProjection(overrides);
  if (projection) await publishNativeAppMenu(projection);
}

describe("native app menu projection and publication", () => {
  beforeEach(() => {
    isTauriRuntime.mockReturnValue(true);
    invoke.mockReset();
    invoke.mockResolvedValue(true);
    buildAppMenuSpec.mockReset();
    buildAppMenuSpec.mockReturnValue(specA);
    resetAppMenuForTests();
  });

  it("pushes a changed spec", async () => {
    await publishCurrentMenu();
    expect(invoke).toHaveBeenCalledTimes(1);
    expect(invoke).toHaveBeenCalledWith("set_app_menu", { sections: specA });
  });

  it("keeps declaration metadata out of the host payload", async () => {
    buildAppMenuSpec.mockReturnValue([
      {
        menu: "file",
        title: "File",
        groups: [[{
          id: "command",
          title: "Command",
          accelerator: "CmdOrCtrl+K",
          bindingId: "binding",
          binding: "Mod+K",
          enabled: true,
        }]],
      },
    ]);
    await publishCurrentMenu();
    expect(invoke).toHaveBeenCalledWith("set_app_menu", {
      sections: [{
        menu: "file",
        title: "File",
        groups: [[{
          id: "command",
          title: "Command",
          accelerator: "CmdOrCtrl+K",
          enabled: true,
        }]],
      }],
    });
  });

  it("preserves nested submenus and check marks in the host payload while stripping declaration metadata", async () => {
    buildAppMenuSpec.mockReturnValue([
      {
        menu: "view",
        title: "View",
        groups: [[{
          id: "submenu:view:2:Line layout",
          title: "Line layout",
          accelerator: null,
          bindingId: null,
          binding: null,
          enabled: true,
          submenu: [
            {
              id: "painted-wolf/platform:editor-line-layout-off",
              title: "Off",
              accelerator: null,
              bindingId: "binding-off",
              binding: "Mod+1",
              enabled: true,
              checked: true,
            },
            {
              id: "painted-wolf/platform:editor-line-layout-wrap",
              title: "Wrap",
              accelerator: null,
              bindingId: null,
              binding: null,
              enabled: true,
              checked: false,
            },
          ],
        }]],
      },
    ]);
    await publishCurrentMenu();
    expect(invoke).toHaveBeenCalledWith("set_app_menu", {
      sections: [{
        menu: "view",
        title: "View",
        groups: [[{
          id: "submenu:view:2:Line layout",
          title: "Line layout",
          accelerator: null,
          enabled: true,
          submenu: [
            {
              id: "painted-wolf/platform:editor-line-layout-off",
              title: "Off",
              accelerator: null,
              enabled: true,
              checked: true,
            },
            {
              id: "painted-wolf/platform:editor-line-layout-wrap",
              title: "Wrap",
              accelerator: null,
              enabled: true,
              checked: false,
            },
          ],
        }]],
      }],
    });
  });

  it("does not re-push an unchanged spec", async () => {
    await publishCurrentMenu();
    await publishCurrentMenu();
    await publishCurrentMenu();
    expect(invoke).toHaveBeenCalledTimes(1);
  });

  it("reasserts the projection when this webview regains focus", async () => {
    await publishCurrentMenu();
    invalidateAppMenuProjection();
    await publishCurrentMenu();
    expect(invoke).toHaveBeenCalledTimes(2);
  });

  it("does not cache a projection the host rejected after focus moved", async () => {
    invoke.mockResolvedValueOnce(false).mockResolvedValueOnce(true);
    await publishCurrentMenu();
    await publishCurrentMenu();
    expect(invoke).toHaveBeenCalledTimes(2);
  });

  it("collapses a same-tick burst into one push of the newest spec", async () => {
    const first = publishCurrentMenu();
    buildAppMenuSpec.mockReturnValue(specB);
    const second = publishCurrentMenu();
    const third = publishCurrentMenu();
    await Promise.all([first, second, third]);

    expect(invoke).toHaveBeenCalledTimes(1);
    expect(invoke).toHaveBeenCalledWith("set_app_menu", { sections: specB });
  });

  it("pushes again when the spec changes after a completed push", async () => {
    await publishCurrentMenu();
    buildAppMenuSpec.mockReturnValue(specB);
    await publishCurrentMenu();
    expect(invoke).toHaveBeenCalledTimes(2);
    expect(invoke).toHaveBeenLastCalledWith("set_app_menu", { sections: specB });
  });

  it("a spec queued mid-flight still lands", async () => {
    let release!: () => void;
    invoke.mockImplementationOnce(
      () => new Promise<boolean>((r) => { release = () => r(true); }),
    );

    const first = publishCurrentMenu();
    await vi.waitFor(() => expect(invoke).toHaveBeenCalledTimes(1));

    buildAppMenuSpec.mockReturnValue(specB);
    const second = publishCurrentMenu();
    release();
    await Promise.all([first, second]);

    expect(invoke).toHaveBeenCalledTimes(2);
    expect(invoke).toHaveBeenLastCalledWith("set_app_menu", { sections: specB });
  });

  it("a failed push is not remembered as pushed", async () => {
    invoke.mockRejectedValueOnce(new Error("denied"));
    const error = vi.spyOn(console, "error").mockImplementation(() => {});

    await publishCurrentMenu();
    expect(error).toHaveBeenCalled();

    await publishCurrentMenu();
    expect(invoke).toHaveBeenCalledTimes(2);
    error.mockRestore();
  });

  it("forgets the previously cached menu after a later push fails or is rejected so re-requesting the old menu re-pushes it", async () => {
    const error = vi.spyOn(console, "error").mockImplementation(() => {});
    try {
      // First push of specA succeeds.
      await publishCurrentMenu();
      expect(invoke).toHaveBeenCalledTimes(1);

      // Next push of specB fails -> cached specA must be forgotten.
      buildAppMenuSpec.mockReturnValue(specB);
      invoke.mockRejectedValueOnce(new Error("menu update failed"));
      await publishCurrentMenu();
      expect(invoke).toHaveBeenCalledTimes(2);

      // Asking for specA again must re-push rather than skipping as unchanged.
      buildAppMenuSpec.mockReturnValue(specA);
      await publishCurrentMenu();
      expect(invoke).toHaveBeenCalledTimes(3);
      expect(invoke).toHaveBeenLastCalledWith("set_app_menu", { sections: specA });

      // Same when the host returns false (focus moved during request).
      buildAppMenuSpec.mockReturnValue(specB);
      invoke.mockResolvedValueOnce(false);
      await publishCurrentMenu();
      expect(invoke).toHaveBeenCalledTimes(4);

      buildAppMenuSpec.mockReturnValue(specA);
      await publishCurrentMenu();
      expect(invoke).toHaveBeenCalledTimes(5);
      expect(invoke).toHaveBeenLastCalledWith("set_app_menu", { sections: specA });
    } finally {
      error.mockRestore();
    }
  });

  it("drains a projection queued behind a failed push without a third publish or early settlement", async () => {
    let rejectFirst!: (reason: Error) => void;
    let resolveSecond!: (applied: boolean) => void;
    invoke
      .mockImplementationOnce(
        () => new Promise<boolean>((_, fail) => { rejectFirst = fail; }),
      )
      .mockImplementationOnce(
        () => new Promise<boolean>((resolve) => { resolveSecond = resolve; }),
      );
    const error = vi.spyOn(console, "error").mockImplementation(() => {});

    const first = publishCurrentMenu();
    await vi.waitFor(() => expect(invoke).toHaveBeenCalledTimes(1));
    buildAppMenuSpec.mockReturnValue(specB);
    let secondSettled = false;
    const queued = publishCurrentMenu().then(() => { secondSettled = true; });

    rejectFirst(new Error("denied"));
    await vi.waitFor(() => expect(invoke).toHaveBeenCalledTimes(2));
    expect(invoke).toHaveBeenLastCalledWith("set_app_menu", { sections: specB });
    expect(secondSettled).toBe(false);

    resolveSecond(true);
    await Promise.all([first, queued]);
    expect(secondSettled).toBe(true);
    expect(error).toHaveBeenCalledTimes(1);
    error.mockRestore();
  });

  it("coalesces multiple updates queued behind a failed push to only the latest spec", async () => {
    const specC = [{ menu: "file", title: "Archivo", groups: [] }];
    let rejectFirst!: (reason: Error) => void;
    invoke.mockImplementationOnce(
      () => new Promise<boolean>((_, fail) => { rejectFirst = fail; }),
    );
    const error = vi.spyOn(console, "error").mockImplementation(() => {});

    const first = publishCurrentMenu();
    await vi.waitFor(() => expect(invoke).toHaveBeenCalledTimes(1));
    buildAppMenuSpec.mockReturnValue(specB);
    const second = publishCurrentMenu();
    buildAppMenuSpec.mockReturnValue(specC);
    const third = publishCurrentMenu();

    rejectFirst(new Error("denied"));
    await Promise.all([first, second, third]);

    expect(invoke).toHaveBeenCalledTimes(2);
    expect(invoke).toHaveBeenLastCalledWith("set_app_menu", { sections: specC });
    expect(error).toHaveBeenCalledTimes(1);
    error.mockRestore();
  });

  it("hands the user's overrides to the model", async () => {
    const overrides = {
      [stockBindingId("session-new")]: "Mod+Alt+T",
    };
    await publishCurrentMenu(overrides);
    expect(buildAppMenuSpec).toHaveBeenCalledWith({ overrides });
  });

  it("is a no-op off Tauri", async () => {
    isTauriRuntime.mockReturnValue(false);
    await publishCurrentMenu();
    expect(invoke).not.toHaveBeenCalled();
    expect(buildAppMenuSpec).not.toHaveBeenCalled();
  });

  it("pushes nothing where the menu opens inside the window", async () => {
    setShortcutPlatformForTests("linux");
    try {
      await publishCurrentMenu();
      expect(invoke).not.toHaveBeenCalled();
      expect(buildAppMenuSpec).not.toHaveBeenCalled();
    } finally {
      setShortcutPlatformForTests(null);
    }
  });

  it("preserves nested submenu items, check state changes, and disabled flags in the host payload", async () => {
    const layoutSpec = (checkedId: "off" | "wrap") => [
      {
        menu: "view",
        title: "View",
        groups: [[{
          id: "submenu:view:2:Line layout",
          title: "Line layout",
          accelerator: null,
          enabled: true,
          submenu: [
            {
              id: "off",
              title: "Off",
              accelerator: "CmdOrCtrl+1",
              bindingId: "binding-off",
              binding: "Mod+1",
              enabled: true,
              checked: checkedId === "off",
            },
            {
              id: "wrap",
              title: "Wrap",
              accelerator: null,
              enabled: true,
              checked: checkedId === "wrap",
            },
            {
              id: "pretty",
              title: "Pretty",
              accelerator: null,
              enabled: false,
              checked: false,
            },
          ],
        }]],
      },
    ];

    buildAppMenuSpec.mockReturnValue(layoutSpec("off"));
    await publishCurrentMenu();
    expect(invoke).toHaveBeenCalledTimes(1);
    expect(invoke).toHaveBeenLastCalledWith("set_app_menu", {
      sections: [{
        menu: "view",
        title: "View",
        groups: [[{
          id: "submenu:view:2:Line layout",
          title: "Line layout",
          accelerator: null,
          enabled: true,
          submenu: [
            { id: "off", title: "Off", accelerator: "CmdOrCtrl+1", enabled: true, checked: true },
            { id: "wrap", title: "Wrap", accelerator: null, enabled: true, checked: false },
            { id: "pretty", title: "Pretty", accelerator: null, enabled: false, checked: false },
          ],
        }]],
      }],
    });

    buildAppMenuSpec.mockReturnValue(layoutSpec("wrap"));
    await publishCurrentMenu();
    expect(invoke).toHaveBeenCalledTimes(2);
    expect(invoke).toHaveBeenLastCalledWith("set_app_menu", {
      sections: [{
        menu: "view",
        title: "View",
        groups: [[{
          id: "submenu:view:2:Line layout",
          title: "Line layout",
          accelerator: null,
          enabled: true,
          submenu: [
            { id: "off", title: "Off", accelerator: "CmdOrCtrl+1", enabled: true, checked: false },
            { id: "wrap", title: "Wrap", accelerator: null, enabled: true, checked: true },
            { id: "pretty", title: "Pretty", accelerator: null, enabled: false, checked: false },
          ],
        }]],
      }],
    });
  });

  it("a build failure never throws into the shell", async () => {
    buildAppMenuSpec.mockImplementation(() => {
      throw new Error("bad spec");
    });
    const debug = vi.spyOn(console, "debug").mockImplementation(() => {});
    await expect(publishCurrentMenu()).resolves.toBeUndefined();
    expect(invoke).not.toHaveBeenCalled();
    debug.mockRestore();
  });
});

describe("attachAppMenuCommands", () => {
  const activate = vi.fn();

  beforeEach(() => {
    isTauriRuntime.mockReturnValue(true);
    invoke.mockReset();
    invoke.mockResolvedValue(true);
    buildAppMenuSpec.mockReset();
    buildAppMenuSpec.mockReturnValue(specA);
    resetAppMenuForTests();
    activate.mockClear();
    menuListener = null;
    seedStockFrame();
  });

  afterEach(() => {
    resetContributionStoreForTest();
  });

  it("dispatches the frame command the clicked item names", async () => {
    const stop = attachAppMenuCommands(activate);
    await Promise.resolve();
    menuListener?.({ payload: stockId("session-new") });
    expect(activate).toHaveBeenCalledWith(stockId("session-new"));
    stop();
  });

  it("ignores an id the hydrated frame does not carry", async () => {
    const stop = attachAppMenuCommands(activate);
    await Promise.resolve();
    menuListener?.({ payload: "acme/pack:not-in-frame" });
    menuListener?.({ payload: 42 });
    expect(activate).not.toHaveBeenCalled();
    stop();
  });

  it("stops native accelerators at a modal shortcut boundary", async () => {
    buildAppMenuSpec.mockReturnValue([
      {
        menu: "file",
        title: "File",
        groups: [[{
          id: stockId("session-new"),
          title: "New chat",
          accelerator: "CmdOrCtrl+N",
          bindingId: stockBindingId("session-new"),
          binding: "Mod+N",
          enabled: true,
        }]],
      },
    ]);
    await publishCurrentMenu();
    const release = claimShortcutBoundary();
    const stop = attachAppMenuCommands(activate);
    await Promise.resolve();

    menuListener?.({ payload: stockId("session-new") });
    expect(activate).not.toHaveBeenCalled();

    release();
    stop();
  });

  it("refuses an accelerator item whose projected chord has no binding behind it", async () => {
    seedStockFrame();
    buildAppMenuSpec.mockReturnValue([
      {
        menu: "help",
        title: "Help",
        groups: [[{
          id: stockId("help-shortcuts"),
          title: "Keyboard shortcuts",
          accelerator: "CmdOrCtrl+/",
          enabled: true,
        }]],
      },
    ]);
    await publishCurrentMenu();
    const stop = attachAppMenuCommands(activate);
    expect(activateAppMenuCommand(stockId("help-shortcuts"))).toBe(false);
    expect(activate).not.toHaveBeenCalled();
    stop();
  });

  it("enforces accelerator gating for entries nested inside submenus", async () => {
    seedStockFrame();
    buildAppMenuSpec.mockReturnValue([
      {
        menu: "help",
        title: "Help",
        groups: [[{
          id: "submenu:help:0:More",
          title: "More",
          accelerator: null,
          bindingId: null,
          binding: null,
          enabled: true,
          submenu: [{
            id: stockId("help-shortcuts"),
            title: "Keyboard shortcuts",
            accelerator: "CmdOrCtrl+/",
            bindingId: null,
            binding: null,
            enabled: true,
          }],
        }]],
      },
    ]);
    await publishCurrentMenu();
    const stop = attachAppMenuCommands(activate);
    expect(activateAppMenuCommand(stockId("help-shortcuts"))).toBe(false);
    expect(activate).not.toHaveBeenCalled();
    stop();
  });

  it("activates enabled nested submenu items and rejects disabled children, containers, and unbound accelerators", async () => {
    seedStockFrame();
    buildAppMenuSpec.mockReturnValue([
      {
        menu: "view",
        title: "View",
        groups: [[{
          id: "submenu:view:2:Line layout",
          title: "Line layout",
          accelerator: null,
          bindingId: null,
          binding: null,
          enabled: true,
          submenu: [
            {
              id: stockId("help-shortcuts"),
              title: "Enabled nested",
              accelerator: null,
              bindingId: null,
              binding: null,
              enabled: true,
              checked: false,
            },
            {
              id: stockId("session-new"),
              title: "Disabled nested",
              accelerator: null,
              bindingId: null,
              binding: null,
              enabled: false,
              checked: false,
            },
            {
              id: stockId("settings-open"),
              title: "Stale accelerator nested",
              accelerator: "CmdOrCtrl+,",
              bindingId: null,
              binding: null,
              enabled: true,
            },
          ],
        }]],
      },
    ]);
    await publishCurrentMenu();
    const stop = attachAppMenuCommands(activate);
    await Promise.resolve();

    expect(activateAppMenuCommand("submenu:view:2:Line layout")).toBe(false);
    expect(activateAppMenuCommand(stockId("session-new"))).toBe(false);
    expect(activateAppMenuCommand(stockId("settings-open"))).toBe(false);
    expect(activate).not.toHaveBeenCalled();

    menuListener?.({ payload: stockId("help-shortcuts") });
    expect(activate).toHaveBeenCalledWith(stockId("help-shortcuts"));
    stop();
  });

  it("re-checks the declaration condition when an accelerator fires", async () => {
    seedStockFrame({ projectOpen: false });
    buildAppMenuSpec.mockReturnValue([
      {
        menu: "file",
        title: "File",
        groups: [[{
          id: stockId("session-new"),
          title: "New chat",
          accelerator: "CmdOrCtrl+N",
          bindingId: stockBindingId("session-new"),
          binding: "Mod+N",
          enabled: true,
        }]],
      },
    ]);
    await publishCurrentMenu();
    const stop = attachAppMenuCommands(activate);
    await Promise.resolve();

    menuListener?.({ payload: stockId("session-new") });
    expect(activate).not.toHaveBeenCalled();

    flush(() => seedStockFrame({ projectOpen: true }));
    menuListener?.({ payload: stockId("session-new") });
    expect(activate).toHaveBeenCalledOnce();
    stop();
  });
});

describe("activateAppMenuCommand", () => {
  beforeEach(() => {
    resetAppMenuForTests();
    resetContributionStoreForTest();
    seedStockFrame();
  });

  it("routes a known, available command to the attached activation", () => {
    const activate = vi.fn();
    const detach = attachAppMenuCommands(activate);
    expect(activateAppMenuCommand(stockId("help-shortcuts"))).toBe(true);
    expect(activate).toHaveBeenCalledWith(stockId("help-shortcuts"));
    expect(activateAppMenuCommand("acme/pack:unknown")).toBe(false);
    detach();
    expect(activateAppMenuCommand(stockId("help-shortcuts"))).toBe(false);
    expect(activate).toHaveBeenCalledTimes(1);
  });

  it("does not listen for native menu events where the menu is in the window", () => {
    setShortcutPlatformForTests("linux");
    try {
      const detach = attachAppMenuCommands(vi.fn());
      expect(menuListener).toBeNull();
      detach();
    } finally {
      setShortcutPlatformForTests(null);
    }
  });
});
