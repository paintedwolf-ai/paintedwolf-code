import { beforeEach, describe, expect, it, vi } from "vitest";
import { createRoot } from "solid-js";

const mockClient = { id: "mock-client" };
let activeClient: typeof mockClient | null = mockClient;
let mockCapabilities: {
  max_attachments: number;
  max_upload_bytes: number;
  max_turn_bytes: number;
} | null = {
  max_attachments: 2,
  max_upload_bytes: 100,
  max_turn_bytes: 150,
};
let mockPendingAttachments: Array<{ id: string; kind: string; byte_size?: number }> = [];
const fileToComposerAttachmentMock = vi.fn();
const stageComposerMutationMock = vi.fn();
const removeComposerDocumentAttachmentMock = vi.fn();

vi.mock("../../platform/connection/app-connection.ts", () => ({
  getLycaonClient: () => activeClient,
}));

vi.mock("./composer-attachments.ts", () => ({
  attachmentTurnBytes: (items: Array<{ byte_size?: number }>) =>
    items.reduce((sum, item) => sum + (item.byte_size ?? 0), 0),
  composerAttachmentCapabilities: () => mockCapabilities,
  fileToComposerAttachment: (...args: unknown[]) =>
    fileToComposerAttachmentMock(...args),
  formatAttachmentBytes: (bytes: number) => `${bytes} B`,
  isByteAttachmentKind: (kind: string) => kind === "text" || kind === "image",
  rejectMessageForCode: (code: string) => `rejected:${code}`,
}));

vi.mock("./composer-attachment-store.ts", () => ({
  pendingAttachmentsForSession: () => mockPendingAttachments,
}));

vi.mock("./composer-document-store.ts", () => ({
  stageComposerMutation: (...args: unknown[]) => stageComposerMutationMock(...args),
  removeComposerDocumentAttachment: (...args: unknown[]) =>
    removeComposerDocumentAttachmentMock(...args),
}));

import { createPastedTextAttachmentController } from "./pasted-text-attachment-controller.ts";

describe("createPastedTextAttachmentController retry limit checks", () => {
  const destination = { projectId: "proj-1", sessionId: "sess-1" };

  beforeEach(() => {
    activeClient = mockClient;
    mockCapabilities = {
      max_attachments: 2,
      max_upload_bytes: 100,
      max_turn_bytes: 150,
    };
    mockPendingAttachments = [];
    fileToComposerAttachmentMock.mockReset();
    stageComposerMutationMock.mockReset();
    removeComposerDocumentAttachmentMock.mockReset();
    fileToComposerAttachmentMock.mockResolvedValue({
      id: "att-new",
      kind: "text",
      byte_size: 20,
    });
    stageComposerMutationMock.mockResolvedValue({ ok: true });
  });

  it("enforces attachment count and byte limits on retry just like initial stage", async () => {
    await createRoot(async (dispose) => {
      try {
        const controller = createPastedTextAttachmentController({
          destination: () => destination,
          clearError: () => {},
        });

        // Initial stage fails because client is disconnected.
        activeClient = null;
        controller.stage("hello pasted content");
        await vi.waitFor(() => {
          expect(controller.visibleUploads()).toHaveLength(1);
          expect(controller.visibleUploads()[0]?.status).toBe("failed");
        });

        // Reconnect, but session now already has max_attachments pending.
        activeClient = mockClient;
        mockPendingAttachments = [
          { id: "a1", kind: "text", byte_size: 10 },
          { id: "a2", kind: "text", byte_size: 10 },
        ];
        const failedItem = controller.visibleUploads()[0]!;
        await controller.retry(failedItem);

        expect(fileToComposerAttachmentMock).not.toHaveBeenCalled();
        expect(controller.visibleUploads()[0]?.status).toBe("failed");
        expect(controller.visibleUploads()[0]?.error).toBe(
          "rejected:attachment_too_large",
        );

        // Also enforce turn byte ceiling on retry.
        mockPendingAttachments = [{ id: "a1", kind: "text", byte_size: 145 }];
        await controller.retry(controller.visibleUploads()[0]!);
        expect(fileToComposerAttachmentMock).not.toHaveBeenCalled();
        expect(controller.visibleUploads()[0]?.status).toBe("failed");
        expect(controller.visibleUploads()[0]?.error).toBe(
          "rejected:attachment_too_large",
        );

        // Positive control: once within limits, retry uploads and clears the pending entry.
        mockPendingAttachments = [{ id: "a1", kind: "text", byte_size: 10 }];
        await controller.retry(controller.visibleUploads()[0]!);
        expect(fileToComposerAttachmentMock).toHaveBeenCalledTimes(1);
        expect(stageComposerMutationMock).toHaveBeenCalledTimes(1);
        expect(controller.visibleUploads()).toHaveLength(0);
      } finally {
        dispose();
      }
    });
  });
});
