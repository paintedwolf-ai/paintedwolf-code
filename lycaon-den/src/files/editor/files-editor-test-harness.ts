import "../../test/document-outbox-fixture.ts";

import {
  filesViewTestFakes,
  resetProjectFilesViewTest,
} from "../components/project-files-view-test-harness.ts";
import {
  beforeEach,
  vi,
} from "vitest";

export const { openInExternalEditor, revealInFileManager } = filesViewTestFakes();

const hoisted = vi.hoisted(() => ({
  copyToClipboard: vi.fn(),
  writeClipboardText: vi.fn(async (_text: string) => {}),
  desktopRuntime: vi.fn(() => false),
}));
export const { copyToClipboard, writeClipboardText, desktopRuntime } = hoisted;

vi.mock("../../platform/runtime.ts", async (original) => ({
  ...await original<typeof import("../../platform/runtime.ts")>(),
  isTauriRuntime: hoisted.desktopRuntime,
}));

vi.mock("../../utils/clipboard.ts", async (original) => {
  const actual = await original<typeof import("../../utils/clipboard.ts")>();
  const write = (...args: [string]) => {
    hoisted.copyToClipboard(...args);
    return hoisted.writeClipboardText(...args);
  };
  return {
    ...actual,
    copyToClipboard: (...args: unknown[]) => hoisted.copyToClipboard(...args),
    writeClipboardText: write,
    createCopyFeedback: (durationMs?: number) =>
      actual.createCopyFeedback(durationMs, async (text, options) => {
        try {
          await write(text);
          options?.onCopied?.();
          return true;
        } catch (error) {
          options?.onFailed?.(error);
          return false;
        }
      }),
  };
});

export function setupFilesEditorTests() {
  beforeEach(() => {
    resetProjectFilesViewTest();
    copyToClipboard.mockReset();
    writeClipboardText.mockReset();
    writeClipboardText.mockResolvedValue(undefined);
    desktopRuntime.mockReturnValue(false);
  });
}
