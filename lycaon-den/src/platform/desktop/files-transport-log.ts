import type { BackendTransportError } from "../connection/request-connectivity.ts";
import { isTauriRuntime } from "../runtime.ts";

/** The native sink can record a failed request even when the engine cannot answer. */
export async function recordFilesTransportFailure(error: BackendTransportError, projectId: string): Promise<void> {
  const event = {
    ...error.request, projectId, timestamp: new Date().toISOString(), notice: "files_tree_unavailable",
    reachability: error.reachability, responseStatus: error.responseStatus,
    phase: error.responseStatus === undefined ? "fetch" : "response",
    cause: error.cause instanceof TypeError ? "TypeError" : error.cause instanceof DOMException ? "DOMException" : "other",
  };
  try {
    if (isTauriRuntime()) {
      const { invoke } = await import("@tauri-apps/api/core");
      await invoke("record_files_transport_failure", { event });
      return;
    }
  } catch {
    // A local logging failure must leave the original notice available.
  }
  console.warn("Files request failed", event);
}
