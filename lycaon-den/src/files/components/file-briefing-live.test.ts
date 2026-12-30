import { beforeEach, describe, expect, it, vi } from "vitest";
import {
  applyFileBriefingEvent,
  getLiveFileBriefing,
  markFileBriefingSourceChanged,
  receiveFileBriefingSnapshot,
  resetFileBriefingLiveForTest,
  subscribeFileBriefings,
} from "./file-briefing-live.ts";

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
const currentRequest = '{"root_id":"r1","path":"main.go","presentation":"current"}';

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

    receiveFileBriefingSnapshot("p1", {
      ...briefingFields,
      attempt_id: "22222222-2222-4222-8222-222222222222",
      root_id: "r1",
      path: "main.go",
      source_sha256: "sha-1",
      status: "complete",
      preview,
      locations: [],
      updated_at: "2026-08-14T00:00:03Z",
    }, currentRequest);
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
      const identity = `${presentation}-request`;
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
    }, "version-1");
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
    }, "version-2");

    expect(getLiveFileBriefing("p1", "version-1")?.sections[0]?.text).toBe("First.");
    expect(getLiveFileBriefing("p1", "version-2")?.sections[0]?.text).toBe("Second.");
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
      }, `request-${index}`);
    }
    expect(getLiveFileBriefing("p1", "request-0")).toBeNull();
    expect(getLiveFileBriefing("p1", "request-128")?.target_key).toBe("target-128");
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
      }, `pending-request-${index}`);
    }
    expect(getLiveFileBriefing("p1", "pending-request-0")).toBeNull();
    expect(getLiveFileBriefing("p1", "pending-request-128")?.target_key).toBe(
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
      }, `request-${index}`);
    }
    expect(getLiveFileBriefing("p1", "request-0")).toBeNull();
    expect(getLiveFileBriefing("p1", "request-256")?.target_key).toBe("target-1");
  });

  it("does not mark a worker briefing stale when a project source file changes", () => {
    const workerRequest = '{"root_id":"r1","path":"main.go","presentation":"current","workspace_key":"ws-worker"}';
    receiveFileBriefingSnapshot("p1", {
      ...briefingFields,
      target_key: "worker-target",
      root_id: "r1",
      path: "main.go",
      source_sha256: "worker-sha",
      status: "complete",
      preview,
      locations: [],
      updated_at: "2026-08-14T00:00:00Z",
    }, workerRequest);
    markFileBriefingSourceChanged("p1", {
      root_id: "r1",
      path: "main.go",
      op: "write",
      after_sha256: "project-sha",
    } as never);
    expect(getLiveFileBriefing("p1", workerRequest)?.stale).not.toBe(true);
  });
});
