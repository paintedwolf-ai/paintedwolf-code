import { flush } from "solid-js";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { cleanup, fireEvent, render, waitFor } from "@solidjs/testing-library";

const invokeMock = vi.fn();

vi.mock("@tauri-apps/api/core", () => ({
  invoke: (...args: unknown[]) => invokeMock(...args),
}));

import { Composer } from "./Composer.tsx";
import { mockAttachmentCapabilities } from "../../api/mocks/fixtures.ts";
import { setPreflightReport } from "../../platform/persistence/preflight-report.ts";
import {
  flushComposerDraftsToDisk,
  resetComposerDraftsForTests,
} from "../../chat/composer/composer-drafts.ts";
import { resetComposerAttachmentsForTests } from "../../chat/composer/composer-attachment-store.ts";
import { resetComposerDocumentStoreForTests } from "../../chat/composer/composer-document-store.ts";
import { resetDispatcherForTests } from "../../shortcuts/dispatcher.ts";
import { resetAppStateSnapshotForTests } from "../../store/app-state-snapshot.ts";
import { setLycaonClientForTest } from "../../platform/connection/app-connection.ts";
import { stubClient } from "../../test/client-fixture.ts";

describe("Composer Linux portal file attachment", () => {
  const win = window as unknown as Record<string, unknown>;
  const originalTauri = win.__TAURI_INTERNALS__;
  const originalPlatform = Object.getOwnPropertyDescriptor(Navigator.prototype, "platform");
  let uploadSpy = vi.fn();

  beforeEach(() => {
    resetAppStateSnapshotForTests();
    resetComposerDraftsForTests();
    resetComposerAttachmentsForTests();
    resetComposerDocumentStoreForTests();
    resetDispatcherForTests();
    uploadSpy = vi.fn(async (_projectId: string, filename: string) => ({
      blob_id: "b".repeat(64),
      filename,
      mime: "text/markdown",
      kind: "text",
      bytes: 5,
    }));
    setLycaonClientForTest(
      stubClient({
        uploadAttachment: uploadSpy,
      }),
    );
    setPreflightReport({
      overall: "ok",
      probes: [],
      attachment_capabilities: mockAttachmentCapabilities,
    });
  });

  afterEach(async () => {
    cleanup();
    resetComposerDocumentStoreForTests();
    if (originalTauri === undefined) {
      delete win.__TAURI_INTERNALS__;
    } else {
      win.__TAURI_INTERNALS__ = originalTauri;
    }
    await flushComposerDraftsToDisk();
    resetComposerDraftsForTests();
    resetComposerAttachmentsForTests();
    resetAppStateSnapshotForTests();
    invokeMock.mockReset();
    setPreflightReport(undefined);
    resetDispatcherForTests();
    if (originalPlatform) {
      Object.defineProperty(Navigator.prototype, "platform", originalPlatform);
    }
  });

  function setRuntime(tauri: boolean, platform: string) {
    if (tauri) {
      win.__TAURI_INTERNALS__ = {};
    } else {
      delete win.__TAURI_INTERNALS__;
    }
    Object.defineProperty(Navigator.prototype, "platform", {
      configurable: true,
      get: () => platform,
    });
  }

  it("routes Linux Tauri Attach file through pick_paths + read_picked_file instead of raw fileInput.click()", async () => {
    setRuntime(true, "Linux x86_64");
    invokeMock.mockImplementation(async (cmd: string, args: Record<string, unknown>) => {
      if (cmd === "pick_paths") {
        return [{ path: "/tmp/note.md", grant: "read-grant-1" }];
      }
      if (cmd === "read_picked_file" && args.grant === "read-grant-1") {
        return { name: "note.md", bytes: Array.from(new TextEncoder().encode("hello")) };
      }
      return {
        projectId: "proj-linux-portal",
        sessionId: "sess-linux-portal",
        revision: 1,
        draft: "",
        attachments: [],
      };
    });

    const { getByTestId, unmount } = render(() => (
      <Composer
        sidecarStatus="connected"
        sessionId="sess-linux-portal"
        projectId="proj-linux-portal"
        onSend={vi.fn()}
      />
    ));
    flush();

    const rawInput = getByTestId("composer-file-input") as HTMLInputElement;
    const rawClickSpy = vi.spyOn(rawInput, "click");
    const attachBtn = getByTestId("composer-attach") as HTMLButtonElement;
    expect(attachBtn.disabled).toBe(false);

    fireEvent.click(attachBtn);
    await waitFor(() => {
      expect(invokeMock).toHaveBeenCalledWith("pick_paths", {
        options: { title: "Attach files", filter: null },
      });
    });
    await waitFor(() => {
      expect(invokeMock).toHaveBeenCalledWith("read_picked_file", {
        grant: "read-grant-1",
        maxBytes: mockAttachmentCapabilities.max_turn_bytes,
      });
    });
    await waitFor(() => {
      expect(uploadSpy).toHaveBeenCalledWith(
        "proj-linux-portal",
        "note.md",
        "text/markdown",
        expect.anything(),
      );
    });
    expect(rawClickSpy).not.toHaveBeenCalled();
    unmount();
  });

  it("keeps raw fileInput.click() fallback outside Linux Tauri", () => {
    setRuntime(false, "MacIntel");

    const { getByTestId } = render(() => (
      <Composer
        sidecarStatus="connected"
        sessionId="sess-web-attach"
        projectId="proj-web-attach"
        onSend={vi.fn()}
      />
    ));
    flush();

    const rawInput = getByTestId("composer-file-input") as HTMLInputElement;
    const rawClickSpy = vi.spyOn(rawInput, "click").mockImplementation(() => {});
    const attachBtn = getByTestId("composer-attach") as HTMLButtonElement;
    expect(attachBtn.disabled).toBe(false);

    fireEvent.click(attachBtn);
    expect(rawClickSpy).toHaveBeenCalledOnce();
    expect(invokeMock).not.toHaveBeenCalled();
  });
});
