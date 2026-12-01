// @vitest-environment jsdom
import { waitFor } from "@solidjs/testing-library";
import { createRoot, createSignal, flush } from "solid-js";
import { expect, it, vi } from "vitest";
import type { LycaonClient } from "../../api/client.ts";
import { stubClient } from "../../test/client-fixture.ts";
import { createDiffsDigests, type DiffsDigestRequest } from "./diffs-digests.ts";

function requests(prefix: string, count: number): DiffsDigestRequest[] {
  return Array.from({ length: count }, (_, index) => {
    const path = `${prefix}-${index}.ts`;
    return { key: path, fact: path, selector: { kind: "current", root_id: "root", path } };
  });
}

it("keeps a queued batch in the project and session that reserved it", async () => {
  let release!: () => void;
  const held = new Promise<void>(resolve => { release = resolve; });
  const digest = vi.fn<LycaonClient["digestSourceComparisons"]>(async (project, request) => {
    if (project === "old" && request.sources.length === 64) await held;
    return { digests: [] };
  });
  const client = stubClient({ digestSourceComparisons: digest });
  const [scope, setScope] = createSignal({ project: "old", session: "old-chat", requests: requests("old", 129) });
  const dispose = createRoot(stop => {
    createDiffsDigests({ client: () => client, projectId: () => scope().project,
      sessionId: () => scope().session, requests: () => scope().requests });
    return stop;
  });
  try {
    await waitFor(() => expect(digest).toHaveBeenCalledTimes(2));
    setScope({ project: "new", session: "new-chat", requests: requests("new", 1) });
    flush();
    await waitFor(() => expect(digest).toHaveBeenCalledTimes(3));
    expect(digest.mock.calls[2]?.slice(0, 2)).toEqual(["new", {
      session_id: "new-chat", sources: [{ kind: "current", root_id: "root", path: "new-0.ts" }],
    }]);
    release();
    await waitFor(() => expect(digest).toHaveBeenCalledTimes(4));
    expect(digest.mock.calls[3]?.slice(0, 2)).toEqual(["old", {
      session_id: "old-chat", sources: [{ kind: "current", root_id: "root", path: "old-128.ts" }],
    }]);
  } finally {
    release();
    dispose();
  }
});
