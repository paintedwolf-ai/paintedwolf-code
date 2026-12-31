import { beforeEach, describe, expect, it, vi } from "vitest";
import {
  applyFileBriefingEvent,
  beginFileBriefingRead,
  getLiveFileBriefing,
  markFileBriefingSourceChanged,
  resetFileBriefingLiveForTest,
  subscribeFileBriefings,
} from "./file-briefing-live.ts";
import type { FileBriefingTarget } from "./file-briefing-target.ts";
import type { FileBriefingResponse, SourceChange } from "../../api/types.ts";

const preview = {
  language: "go",
  line_count: 20,
};

const briefingFields = {
  target_key: "target-1",
  attempt_id: "11111111-1111-4111-8111-111111111111",
  presentation: "current" as const,
  sections: [],
  fallback_text: "",
  truncated: false,
};

const eventFields = {
  target_key: "target-1",
  attempt_id: "11111111-1111-4111-8111-111111111111",
  presentation: "current" as const,
  fallback_text: "",
  truncated: false,
};
const currentRequest: FileBriefingTarget = { root_id: "r1", path: "main.go", presentation: "current" };

const versionTarget = (id: string): FileBriefingTarget => ({ root_id: "r1", path: "main.go", presentation: "version", version_id: id });

/** An answer whose read began before anything that follows it in the test. */
function receiveFileBriefingSnapshot(
  projectId: string,
  response: FileBriefingResponse,
  target: FileBriefingTarget = { root_id: response.root_id, path: response.path, presentation: response.presentation },
) {
  return beginFileBriefingRead(projectId, target)(response);
}

describe("file briefing live store", () => {
  beforeEach(resetFileBriefingLiveForTest);

  it("seals with validated sections and their evidence, ignoring older updates", () => {
    const listener = vi.fn();
    subscribeFileBriefings(listener);
    receiveFileBriefingSnapshot("p1", {
      ...briefingFields,
      root_id: "r1",
      path: "main.go",
      source_sha256: "sha-1",
      status: "pending",
      preview,
      locations: [{ line: 8, name: "Serve", kind: "function" }],
      updated_at: "2026-08-14T00:00:00Z",
    }, currentRequest);
    applyFileBriefingEvent({
      ...eventFields,
      project_id: "p1",
      root_id: "r1",
      path: "main.go",
      source_sha256: "sha-1",
      status: "complete",
      preview,
      sections: [{ kind: "purpose", text: "Final explanation." }],
      evidence_ref: { project_id: "p1", record_id: "rec" },
      updated_at: "2026-08-14T00:00:03Z",
    });
    expect(getLiveFileBriefing("p1", currentRequest)).toMatchObject({
      status: "complete",
      sections: [{ kind: "purpose", text: "Final explanation." }],
      evidence_ref: { project_id: "p1", record_id: "rec" },
      locations: [{ line: 8, name: "Serve", kind: "function" }],
    });
    applyFileBriefingEvent({
      ...eventFields,
      project_id: "p1",
      root_id: "r1",
      path: "main.go",
      source_sha256: "sha-1",
      status: "pending",
      updated_at: "2026-08-14T00:00:02Z",
    });
    expect(getLiveFileBriefing("p1", currentRequest)?.status).toBe("complete");
    expect(listener).toHaveBeenCalled();
  });

  it("rejects late updates from an earlier generation attempt", () => {
    receiveFileBriefingSnapshot("p1", {
      ...briefingFields,
      root_id: "r1",
      path: "main.go",
      source_sha256: "sha-1",
      status: "pending",
      preview,
      locations: [],
      updated_at: "2026-08-14T00:00:00Z",
    }, currentRequest);
    receiveFileBriefingSnapshot("p1", {
      ...briefingFields,
      attempt_id: "22222222-2222-4222-8222-222222222222",
      root_id: "r1",
      path: "main.go",
      source_sha256: "sha-1",
      status: "pending",
      preview,
      locations: [],
      updated_at: "2026-08-14T00:00:01Z",
    }, currentRequest);
    applyFileBriefingEvent({
      ...eventFields,
      project_id: "p1",
      root_id: "r1",
      path: "main.go",
      source_sha256: "sha-1",
      status: "complete",
      sections: [{ kind: "purpose", text: "Stale explanation." }],
      updated_at: "2026-08-14T00:00:02Z",
    });
    expect(getLiveFileBriefing("p1", currentRequest)).toMatchObject({
      attempt_id: "22222222-2222-4222-8222-222222222222",
      status: "pending",
    });
  });

  it("marks only the changed source revision stale", () => {
    receiveFileBriefingSnapshot("p1", {
      ...briefingFields,
      root_id: "r1",
      path: "main.go",
      source_sha256: "sha-1",
      status: "complete",
      preview,
      locations: [],
      updated_at: "2026-08-14T00:00:00Z",
    }, currentRequest);
    const readBeforeChange = beginFileBriefingRead("p1", currentRequest);
    markFileBriefingSourceChanged("p1", {
      root_id: "r1",
      path: "main.go",
      op: "write",
      origin: "user",
      after_sha256: "sha-2",
      changed_at: "2026-08-14T00:00:01Z",
    });
    expect(getLiveFileBriefing("p1", currentRequest)?.stale).toBe(true);

    applyFileBriefingEvent({
      ...eventFields,
      project_id: "p1",
      root_id: "r1",
      path: "main.go",
      source_sha256: "sha-1",
      status: "complete",
      updated_at: "2026-08-14T00:00:02Z",
    });
    expect(getLiveFileBriefing("p1", currentRequest)?.stale).toBe(true);

    readBeforeChange({
      ...briefingFields,
      attempt_id: "22222222-2222-4222-8222-222222222222",
      root_id: "r1",
      path: "main.go",
      source_sha256: "sha-1",
      status: "complete",
      preview,
      locations: [],
      updated_at: "2026-08-14T00:00:03Z",
    });
    expect(getLiveFileBriefing("p1", currentRequest)?.stale).toBe(true);

    receiveFileBriefingSnapshot("p1", {
      ...briefingFields,
      attempt_id: "33333333-3333-4333-8333-333333333333",
      root_id: "r1",
      path: "main.go",
      source_sha256: "sha-2",
      status: "complete",
      preview,
      locations: [],
      updated_at: "2026-08-14T00:00:04Z",
    }, currentRequest);
    expect(getLiveFileBriefing("p1", currentRequest)?.stale).toBe(false);
  });

  it("does not stale immutable document or retained-version briefings", () => {
    for (const presentation of ["document", "version"] as const) {
      const identity: FileBriefingTarget = {
        root_id: "r1", path: "main.go", presentation,
        ...(presentation === "document" ? { document_id: "d1", document_revision: 1 } : { version_id: "v1" }),
      };
      receiveFileBriefingSnapshot("p1", {
        ...briefingFields,
        target_key: `${presentation}-target`,
        presentation,
        root_id: "r1",
        path: "main.go",
        source_sha256: "sha-1",
        status: "complete",
        preview,
        locations: [],
        updated_at: "2026-08-14T00:00:00Z",
      }, identity);
      markFileBriefingSourceChanged("p1", {
        root_id: "r1",
        path: "main.go",
        op: "write",
        origin: "user",
        after_sha256: "sha-2",
        changed_at: "2026-08-14T00:00:01Z",
      });
      expect(getLiveFileBriefing("p1", identity)?.stale).toBe(false);
    }
  });

  it("keeps exact targets separate for the same file", () => {
    receiveFileBriefingSnapshot("p1", {
      ...briefingFields,
      root_id: "r1",
      path: "main.go",
      source_sha256: "sha-1",
      status: "complete",
      preview,
      locations: [],
      sections: [{ kind: "purpose", text: "First." }],
      updated_at: "2026-08-14T00:00:00Z",
    }, versionTarget("version-1"));
    receiveFileBriefingSnapshot("p1", {
      ...briefingFields,
      target_key: "target-2",
      root_id: "r1",
      path: "main.go",
      source_sha256: "sha-2",
      status: "complete",
      preview,
      locations: [],
      sections: [{ kind: "purpose", text: "Second." }],
      updated_at: "2026-08-14T00:00:01Z",
    }, versionTarget("version-2"));

    expect(getLiveFileBriefing("p1", versionTarget("version-1"))?.sections[0]?.text).toBe("First.");
    expect(getLiveFileBriefing("p1", versionTarget("version-2"))?.sections[0]?.text).toBe("Second.");
  });

  it("bounds settled in-process cache entries", () => {
    for (let index = 0; index < 129; index += 1) {
      receiveFileBriefingSnapshot("p1", {
        ...briefingFields,
        target_key: `target-${index}`,
        root_id: "r1",
        path: `file-${index}.go`,
        source_sha256: `sha-${index}`,
        status: "complete",
        preview,
        locations: [],
        updated_at: new Date(Date.UTC(2026, 7, 14, 0, 0, index)).toISOString(),
      }, versionTarget(`request-${index}`));
    }
    expect(getLiveFileBriefing("p1", versionTarget("request-0"))).toBeNull();
    expect(getLiveFileBriefing("p1", versionTarget("request-128"))?.target_key).toBe("target-128");
  });

  it("bounds in-flight in-process cache entries", () => {
    for (let index = 0; index < 129; index += 1) {
      receiveFileBriefingSnapshot("p1", {
        ...briefingFields,
        target_key: `pending-${index}`,
        root_id: "r1",
        path: `pending-${index}.go`,
        source_sha256: `pending-sha-${index}`,
        status: "pending",
        preview,
        locations: [],
        updated_at: new Date(Date.UTC(2026, 7, 14, 0, 0, index)).toISOString(),
      }, versionTarget(`pending-request-${index}`));
    }
    expect(getLiveFileBriefing("p1", versionTarget("pending-request-0"))).toBeNull();
    expect(getLiveFileBriefing("p1", versionTarget("pending-request-128"))?.target_key).toBe(
      "pending-128",
    );
  });

  it("bounds request identities that share one briefing", () => {
    for (let index = 0; index < 257; index += 1) {
      receiveFileBriefingSnapshot("p1", {
        ...briefingFields,
        root_id: "r1",
        path: "main.go",
        source_sha256: "sha-1",
        status: "complete",
        preview,
        locations: [],
        updated_at: "2026-08-14T00:00:00Z",
      }, versionTarget(`request-${index}`));
    }
    expect(getLiveFileBriefing("p1", versionTarget("request-0"))).toBeNull();
    expect(getLiveFileBriefing("p1", versionTarget("request-256"))?.target_key).toBe("target-1");
  });

  const current = (sha: string, target: FileBriefingTarget = currentRequest) => beginFileBriefingRead("p1", target)({
    ...briefingFields, root_id: "r1", path: "main.go", source_sha256: sha, status: "complete", preview, locations: [],
    updated_at: "2026-08-14T00:00:00Z",
  });
  const change = (after: string | undefined, workspaceId = "ws-main") => markFileBriefingSourceChanged("p1", {
    root_id: "r1", path: "main.go", op: "write", origin: "user", after_sha256: after, changed_at: "2026-08-14T00:00:01Z",
  } as SourceChange, workspaceId);

  it("marks only the checkout whose file changed, even when checkouts share one briefing", () => {
    const main: FileBriefingTarget = { ...currentRequest, checkout: { checkoutTarget: "project" }, workspace_id: "ws-main" };
    const linked: FileBriefingTarget = { ...currentRequest, checkout: { worktreeId: "wt-b" }, workspace_id: "ws-linked" };
    const worker: FileBriefingTarget = { ...currentRequest, workspace_key: "ws-worker" };
    for (const target of [main, linked, worker]) current("sha-1", target);
    const stale = () => [main, linked, worker].map((target) => getLiveFileBriefing("p1", target)?.stale);
    change("sha-2");
    expect(stale()).toEqual([true, false, false]);
    change("sha-3", "ws-linked");
    expect(stale()).toEqual([true, true, false]);
  });

  it("follows the file back to the summarized bytes", () => {
    current("sha-1");
    change("sha-2");
    expect(getLiveFileBriefing("p1", currentRequest)?.stale).toBe(true);
    change("sha-1");
    expect(getLiveFileBriefing("p1", currentRequest)?.stale).toBe(false);
  });

  it("clears the mark when a read that began after the change finds the same bytes", () => {
    current("sha-1");
    const early = beginFileBriefingRead("p1", currentRequest);
    change(undefined);
    const answer = {
      ...briefingFields, root_id: "r1", path: "main.go", source_sha256: "sha-1", status: "complete" as const, preview, locations: [],
      updated_at: "2026-08-14T00:00:00Z",
    };
    expect(early(answer).stale).toBe(true);
    expect(beginFileBriefingRead("p1", currentRequest)(answer).stale).toBe(false);
  });
});
