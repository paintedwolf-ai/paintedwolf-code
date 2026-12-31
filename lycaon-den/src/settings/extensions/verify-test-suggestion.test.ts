import { stubClient } from "../../test/client-fixture.ts";
import { createRoot, createSignal } from "solid-js";
import { beforeEach, describe, expect, it, vi } from "vitest";
import type { LycaonClient } from "../../api/client.ts";
import type { VerifySettingsResponse } from "../../api/types.ts";
import { noticeScopeKey, projectScope } from "../../notices/notice-scope.ts";
import { createNoticeStore, registerNoticePublisher } from "../../notices/notice-store.ts";
import { createAppStore } from "../../store/app-state.ts";
import { createVerifyTestSuggestion } from "./verify-test-suggestion.ts";

const getVerifySettings = vi.fn();
const updateVerifySettings = vi.fn();
const dismissVerifySettings = vi.fn();

const client = stubClient({
  getVerifySettings,
  updateVerifySettings,
  dismissVerifySettings,
});

function docFor(projectId: string): VerifySettingsResponse {
  return {
    scope: "project",
    test: "",
    verify_path: ".paintedwolf/verify.yaml",
    detected_command: `./task check-${projectId}`,
    detected_source: "README.md",
    backend_configured: true,
    suggestion_state: "suggest",
  };
}

const flush = () => new Promise((resolve) => setTimeout(resolve, 0));

describe("createVerifyTestSuggestion", () => {
  beforeEach(() => {
    vi.clearAllMocks();
  });

  it("asks nothing until the backend is connected, then loads", async () => {
    getVerifySettings.mockResolvedValue(docFor("a"));
    await createRoot(async (dispose) => {
      const [connected, setConnected] = createSignal(false);
      const suggestion = createVerifyTestSuggestion({
        client: () => (connected() ? client : null),
        appStore: createAppStore(),
        projectId: () => "a",
      });
      await flush();
      expect(getVerifySettings).not.toHaveBeenCalled();
      expect(suggestion.suggesting()).toBe(false);

      setConnected(true);
      await flush();
      expect(suggestion.suggesting()).toBe(true);
      expect(suggestion.detectedCommand()).toBe("./task check-a");
      dispose();
    });
  });

  // Late responses must remain bound to their project.
  it("drops a load that lands after the project changed", async () => {
    const pending = new Map<string, (doc: VerifySettingsResponse) => void>();
    getVerifySettings.mockImplementation(
      (projectId: string) =>
        new Promise((resolve) => pending.set(projectId, resolve)),
    );

    await createRoot(async (dispose) => {
      const [projectId, setProjectId] = createSignal("a");
      const suggestion = createVerifyTestSuggestion({
        client: () => client,
        appStore: createAppStore(),
        projectId,
      });
      await flush();
      setProjectId("b");
      await flush();

      // Project "b" answers first; "a" answers late and must not be shown.
      pending.get("b")?.(docFor("b"));
      await flush();
      pending.get("a")?.(docFor("a"));
      await flush();

      expect(suggestion.detectedCommand()).toBe("./task check-b");
      dispose();
    });
  });

  it("sets the detected command and stops suggesting", async () => {
    getVerifySettings.mockResolvedValue(docFor("a"));
    updateVerifySettings.mockResolvedValue({
      ...docFor("a"),
      test: "./task check-a",
      suggestion_state: "accepted",
    } satisfies VerifySettingsResponse);

    await createRoot(async (dispose) => {
      const suggestion = createVerifyTestSuggestion({
        client: () => client,
        appStore: createAppStore(),
        projectId: () => "a",
      });
      await flush();
      await suggestion.accept();
      expect(updateVerifySettings).toHaveBeenCalledWith(
        { test: "./task check-a" },
        "a",
      );
      expect(suggestion.suggesting()).toBe(false);
      dispose();
    });
  });

  it("drops a pre-write GET that resolves after accept or dismiss", async () => {
    for (const action of ["accept", "dismiss"] as const) {
      vi.clearAllMocks();
      let resolveStaleGet!: (doc: VerifySettingsResponse) => void;
      getVerifySettings
        .mockResolvedValueOnce(docFor("a"))
        .mockImplementationOnce(
          () => new Promise<VerifySettingsResponse>((resolve) => { resolveStaleGet = resolve; }),
        );
      updateVerifySettings.mockResolvedValue({
        ...docFor("a"),
        test: "./task check-a",
        suggestion_state: "accepted",
      } satisfies VerifySettingsResponse);
      dismissVerifySettings.mockResolvedValue({
        ...docFor("a"),
        suggestion_state: "dismissed",
        dismissed: true,
      } satisfies VerifySettingsResponse);

      await createRoot(async (dispose) => {
        const appStore = createAppStore();
        const suggestion = createVerifyTestSuggestion({
          client: () => client,
          appStore,
          projectId: () => "a",
        });
        await flush();
        expect(suggestion.suggesting()).toBe(true);

        // Start a second GET before the write, then finish the write first.
        appStore.actions.bumpVerifyDetectRevision();
        await flush();
        await (action === "accept" ? suggestion.accept() : suggestion.dismiss());
        expect(suggestion.suggesting()).toBe(false);

        // Pre-write GET resolves last and must not resurrect the suggestion.
        resolveStaleGet(docFor("a"));
        await flush();
        expect(suggestion.suggesting()).toBe(false);
        dispose();
      });
    }
  });

  it("drops an old client write reply after reconnecting with a new client on the same project", async () => {
    let resolveOldWrite!: (doc: VerifySettingsResponse) => void;
    const oldClient = stubClient({
      getVerifySettings: vi.fn().mockResolvedValue(docFor("a")),
      updateVerifySettings: vi.fn(
        () => new Promise<VerifySettingsResponse>((resolve) => { resolveOldWrite = resolve; }),
      ),
    });
    const newClient = stubClient({
      getVerifySettings: vi.fn().mockResolvedValue({
        ...docFor("a"),
        detected_command: "./task check-new",
        suggestion_state: "suggest",
      } satisfies VerifySettingsResponse),
    });

    await createRoot(async (dispose) => {
      const [activeClient, setActiveClient] = createSignal<LycaonClient>(oldClient);
      const suggestion = createVerifyTestSuggestion({
        client: activeClient,
        appStore: createAppStore(),
        projectId: () => "a",
      });
      await flush();

      const pendingWrite = suggestion.accept();
      setActiveClient(newClient);
      await flush();
      expect(suggestion.detectedCommand()).toBe("./task check-new");
      expect(suggestion.suggesting()).toBe(true);

      resolveOldWrite({
        ...docFor("a"),
        test: "./task check-a",
        suggestion_state: "accepted",
      });
      await pendingWrite;
      await flush();

      expect(suggestion.detectedCommand()).toBe("./task check-new");
      expect(suggestion.suggesting()).toBe(true);
      dispose();
    });
  });

  it("drops a stale write reply after switching away and back to the same project", async () => {
    let resolveOldWrite!: (doc: VerifySettingsResponse) => void;
    getVerifySettings
      .mockResolvedValueOnce(docFor("a"))
      .mockResolvedValueOnce(docFor("b"))
      .mockResolvedValueOnce({
        ...docFor("a"),
        detected_command: "./task check-a-fresh",
        suggestion_state: "suggest",
      } satisfies VerifySettingsResponse);
    updateVerifySettings.mockImplementationOnce(
      () => new Promise<VerifySettingsResponse>((resolve) => { resolveOldWrite = resolve; }),
    );

    await createRoot(async (dispose) => {
      const [projectId, setProjectId] = createSignal("a");
      const suggestion = createVerifyTestSuggestion({
        client: () => client,
        appStore: createAppStore(),
        projectId,
      });
      await flush();

      const pendingWrite = suggestion.accept();
      setProjectId("b");
      await flush();
      setProjectId("a");
      await flush();
      expect(suggestion.detectedCommand()).toBe("./task check-a-fresh");

      resolveOldWrite({
        ...docFor("a"),
        test: "./task check-a",
        suggestion_state: "accepted",
      });
      await pendingWrite;
      await flush();

      expect(suggestion.detectedCommand()).toBe("./task check-a-fresh");
      expect(suggestion.suggesting()).toBe(true);
      dispose();
    });
  });

  it("preserves current suggestion on failed write, surfaces rejection, and allows retry and post-write invalidation", async () => {
    const appStore = createAppStore();
    getVerifySettings
      .mockResolvedValueOnce(docFor("a"))
      .mockResolvedValueOnce({
        ...docFor("a"),
        detected_command: "./task check-updated",
        suggestion_state: "suggest",
      } satisfies VerifySettingsResponse);
    updateVerifySettings
      .mockRejectedValueOnce(new Error("save failed"))
      .mockResolvedValueOnce({
        ...docFor("a"),
        test: "./task check-a",
        suggestion_state: "accepted",
      } satisfies VerifySettingsResponse);

    await createRoot(async (dispose) => {
      const suggestion = createVerifyTestSuggestion({
        client: () => client,
        appStore,
        projectId: () => "a",
      });
      await flush();
      expect(suggestion.suggesting()).toBe(true);

      await expect(suggestion.accept()).rejects.toThrow("save failed");
      expect(suggestion.busy()).toBe(false);
      expect(suggestion.suggesting()).toBe(true);
      expect(suggestion.detectedCommand()).toBe("./task check-a");

      await suggestion.accept();
      expect(suggestion.busy()).toBe(false);
      expect(suggestion.suggesting()).toBe(false);

      // Fresh post-write invalidation reloads the latest suggestion state.
      appStore.actions.bumpVerifyDetectRevision();
      await flush();
      expect(suggestion.suggesting()).toBe(true);
      expect(suggestion.detectedCommand()).toBe("./task check-updated");
      dispose();
    });
  });

  it("reports failure to the current project notice scope once and does not leak stale scope rejections", async () => {
    const noticeStore = createNoticeStore();
    const publishSpy = vi.spyOn(noticeStore, "publish");
    registerNoticePublisher(noticeStore);
    try {
      let rejectStale!: (err: Error) => void;
      getVerifySettings
        .mockResolvedValueOnce(docFor("a"))
        .mockResolvedValueOnce(docFor("b"));
      updateVerifySettings
        .mockRejectedValueOnce(new Error("permission denied"))
        .mockImplementationOnce(
          () => new Promise<VerifySettingsResponse>((_, reject) => { rejectStale = reject; }),
        );

      await createRoot(async (dispose) => {
        const [projectId, setProjectId] = createSignal("a");
        const suggestion = createVerifyTestSuggestion({
          client: () => client,
          appStore: createAppStore(),
          projectId,
        });
        await flush();

        // Current-intent failure surfaces one notice in project "a".
        await expect(suggestion.accept()).rejects.toThrow("permission denied");
        expect(publishSpy).toHaveBeenCalledTimes(1);
        const projectANotices = noticeStore.index().get(noticeScopeKey(projectScope("a"))) ?? [];
        expect(projectANotices).toHaveLength(1);
        expect(projectANotices[0]).toMatchObject({
          code: "verify_test_suggestion_failed",
        });
        expect(projectANotices[0]?.message).toContain("permission denied");

        // Switch from "a" to "b" while a write for "a" is in flight; when "a" rejects,
        // it must not report into "b" or duplicate into "a".
        const pendingStale = suggestion.accept();
        setProjectId("b");
        await flush();
        rejectStale(new Error("stale failure"));
        await expect(pendingStale).rejects.toThrow("stale failure");

        expect(publishSpy).toHaveBeenCalledTimes(1);
        expect(noticeStore.index().get(noticeScopeKey(projectScope("b"))) ?? []).toHaveLength(0);
        const noticesAfterStale = noticeStore.index().get(noticeScopeKey(projectScope("a"))) ?? [];
        expect(noticesAfterStale).toHaveLength(1);
        expect(noticesAfterStale[0]).toMatchObject({
          code: "verify_test_suggestion_failed",
        });
        dispose();
      });
    } finally {
      registerNoticePublisher(null);
    }
  });

  it("reports a write failure even when an unrelated settings event fires mid-flight", async () => {
    const noticeStore = createNoticeStore();
    const publishSpy = vi.spyOn(noticeStore, "publish");
    registerNoticePublisher(noticeStore);
    try {
      let rejectWrite!: (err: Error) => void;
      getVerifySettings.mockResolvedValue(docFor("a"));
      updateVerifySettings.mockImplementationOnce(
        () => new Promise<VerifySettingsResponse>((_, reject) => { rejectWrite = reject; }),
      );

      await createRoot(async (dispose) => {
        const appStore = createAppStore();
        const suggestion = createVerifyTestSuggestion({
          client: () => client,
          appStore,
          projectId: () => "a",
        });
        await flush();
        await vi.waitFor(() => expect(suggestion.suggesting()).toBe(true));

        const pending = suggestion.accept();
        // Unrelated settings event arrives while the write is still in flight.
        appStore.actions.bumpVerifyDetectRevision();
        await flush();

        rejectWrite(new Error("write failed"));
        await expect(pending).rejects.toThrow("write failed");

        const notices = noticeStore.index().get(noticeScopeKey(projectScope("a"))) ?? [];
        expect(notices).toHaveLength(1);
        expect(notices[0]?.code).toBe("verify_test_suggestion_failed");
        expect(notices[0]?.message).toContain("write failed");
        dispose();
      });
    } finally {
      registerNoticePublisher(null);
    }
  });
});
