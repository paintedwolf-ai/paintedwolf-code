import { afterEach, beforeEach, expect, it, vi } from "vitest";
import { exportSessionTranscript, runBackupNow, runRestoreBackup } from "./data-backup-actions.ts";
import { LycaonApiError } from "../../api/http.ts";
import { selectProjectNoticeGroups } from "../../notices/notice-select.ts";
import { createNoticeStore, registerNoticePublisher } from "../../notices/notice-store.ts";
import { stubClient } from "../../test/client-fixture.ts";

const { pick, transfer, confirm, download } = vi.hoisted(() => ({ pick: vi.fn(), transfer: vi.fn(), confirm: vi.fn(), download: vi.fn() }));
vi.mock("../../platform/runtime.ts", () => ({ isTauriRuntime: () => true }));
vi.mock("../../platform/persistence/backup-transfer.ts", () => ({ pickNativeBackup: pick, transferNativeBackup: transfer }));
vi.mock("../../platform/files/save-file.ts", () => ({ downloadExport: download }));
vi.mock("../../platform/interaction/confirm-dialog.ts", () => ({ confirmDestructive: confirm }));

beforeEach(() => {
  vi.clearAllMocks();
  pick.mockResolvedValue("grant");
  transfer.mockResolvedValue({ saved: true });
  confirm.mockResolvedValue(true);
});
afterEach(() => registerNoticePublisher(null));

it("desktop export never requests a renderer Blob", async () => {
  const client = stubClient({ exportBackup: vi.fn() });
  await expect(runBackupNow(client)).resolves.toEqual({ kind: "saved" });
  expect(client.exportBackup).not.toHaveBeenCalled();
  expect(transfer).toHaveBeenCalledWith("grant", false, undefined);
});

it("a cancelled picker performs no export", async () => {
  pick.mockResolvedValue(null);
  await expect(runBackupNow(stubClient())).resolves.toEqual({ kind: "cancelled" });
  expect(transfer).not.toHaveBeenCalled();
});

it("restore obtains confirmation before sending the selected file", async () => {
  confirm.mockResolvedValue(false);
  await expect(runRestoreBackup(stubClient())).resolves.toEqual({ kind: "cancelled" });
  expect(transfer).not.toHaveBeenCalled();
});

it("restores through the grant without reading file bytes into the renderer", async () => {
  const result = { restart_required: true, recovery_copy_path: "/data/recovery" };
  transfer.mockResolvedValue(result);
  const client = stubClient({ restoreBackup: vi.fn() });
  await expect(runRestoreBackup(client)).resolves.toMatchObject({ kind: "staged", result });
  expect(client.restoreBackup).not.toHaveBeenCalled();
  expect(transfer).toHaveBeenCalledWith("grant", true, undefined);
});

it.each([
  ["the host cannot read the chat", () => Promise.reject(new LycaonApiError("internal error", 500, "internal_error" as never, { title: "Something failed" })), { kind: "saved" }],
  ["the file cannot be written", () => Promise.resolve({ blob: new Blob(), filename: "chat.md" }), "disk full"],
] as const)("a chat export tells the person once when %s", async (_, read, written) => {
  const store = createNoticeStore();
  registerNoticePublisher(store);
  if (typeof written === "string") download.mockRejectedValue(written);
  else download.mockResolvedValue(written);
  await exportSessionTranscript(stubClient({ exportSessionTranscript: vi.fn(read) }), "s1", "md", "p1");
  const groups = selectProjectNoticeGroups(store.index());
  expect(groups.map((group) => [group.projectId, group.notices.length])).toEqual([["p1", 1]]);
});

it("a finished or cancelled chat export reports nothing", async () => {
  const store = createNoticeStore();
  registerNoticePublisher(store);
  const client = stubClient({ exportSessionTranscript: vi.fn(async () => ({ blob: new Blob(), filename: "chat.md" })) });
  for (const kind of ["saved", "cancelled"]) {
    download.mockResolvedValue({ kind });
    await exportSessionTranscript(client, "s1", "json", "p1");
  }
  expect(store.index().size).toBe(0);
});
