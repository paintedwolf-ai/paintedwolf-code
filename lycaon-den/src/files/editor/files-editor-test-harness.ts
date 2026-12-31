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

vi.mock("../../utils/clipboard.ts", () => ({
  copyToClipboard: (...args: unknown[]) => hoisted.copyToClipboard(...args),
  writeClipboardText: (...args: [string]) => {
    hoisted.copyToClipboard(...args);
    return hoisted.writeClipboardText(...args);
  },
}));

export function setupFilesEditorTests() {
  beforeEach(() => {
    resetProjectFilesViewTest();
    copyToClipboard.mockReset();
    writeClipboardText.mockReset();
    writeClipboardText.mockResolvedValue(undefined);
    desktopRuntime.mockReturnValue(false);
  });
}
