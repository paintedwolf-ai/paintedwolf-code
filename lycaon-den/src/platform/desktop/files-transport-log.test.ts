// @vitest-environment jsdom
import { afterEach, expect, it, vi } from "vitest";
import { lycaonJson } from "../../api/http.ts";
import { reportSurfaceFailure } from "../../notices/surface-failure.ts";
import { BackendTransportError } from "../connection/request-connectivity.ts";
import { recordFilesTransportFailure } from "./files-transport-log.ts";

const invoke = vi.hoisted(() => vi.fn());
vi.mock("@tauri-apps/api/core", () => ({ invoke }));
const copy = { code: "files_tree_unavailable", title: "Files unavailable", suggestedAction: "Reopen Files." };

afterEach(() => {
  vi.unstubAllGlobals();
  vi.restoreAllMocks();
  invoke.mockReset();
});

it.each(["fetch", "response"] as const)("correlates a %s failure with the engine access log", async phase => {
  vi.stubGlobal("__TAURI_INTERNALS__", {});
  const failure = new TypeError("sensitive browser error");
  const fetch = vi.fn();
  if (phase === "fetch") fetch.mockRejectedValueOnce(failure);
  else fetch.mockResolvedValueOnce(new Response(new ReadableStream({ start: stream => stream.error(failure) })));
  fetch.mockResolvedValueOnce(new Response('{"status":"ok"}'));
  vi.stubGlobal("fetch", fetch);
  const error = await lycaonJson({ baseUrl: "http://127.0.0.1:8787", apiToken: "secret-token" },
    "/v1/projects/p1/source/views/v1/presentations/p2/search?q=private-query").catch((cause: unknown) => cause);
  expect(error).toBeInstanceOf(BackendTransportError);
  reportSurfaceFailure(copy, error, "p1");
  const id = fetch.mock.calls[0]![1].headers.get("X-Request-ID");
  expect(id).toMatch(/^[\da-f-]{36}$/);
  await vi.waitFor(() => expect(invoke).toHaveBeenCalledWith("record_files_transport_failure", { event: expect.objectContaining({
    requestId: id, projectId: "p1", method: "GET", phase, reachability: "reachable", cause: "TypeError",
    responseStatus: phase === "response" ? 200 : undefined,
    route: "/v1/projects/{id}/source/views/{view_id}/presentations/{presentation_id}/search",
  }) }));
  expect(JSON.stringify(invoke.mock.calls)).not.toMatch(/secret-token|private-query|sensitive browser error/);
});

it("keeps diagnostic evidence in the console if the native log is unavailable", async () => {
  vi.stubGlobal("__TAURI_INTERNALS__", {});
  invoke.mockRejectedValue(new Error("disk unavailable"));
  const warn = vi.spyOn(console, "warn").mockImplementation(() => {});
  await recordFilesTransportFailure(new BackendTransportError(new Error("lost"), "reachable"), "p1");
  expect(warn).toHaveBeenCalledWith("Files request failed", expect.objectContaining({ cause: "other" }));
});
